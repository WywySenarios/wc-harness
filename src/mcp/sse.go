package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// sseSession speaks the legacy HTTP+SSE transport: one long-lived GET stream for server messages and a POST endpoint for client messages.
type sseSession struct {
	url     string
	auth    string
	http    *http.Client
	timeout time.Duration

	ctx    context.Context
	cancel context.CancelFunc
	body   io.ReadCloser

	mu        sync.Mutex
	postURL   string
	pending   map[int64]chan rpcResponse
	nextID    int64
	err       error
	ready     chan struct{}
	readyOnce sync.Once
}

func dialSSE(ctx context.Context, server Server, authorization string) (*sseSession, error) {
	sessionCtx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(sessionCtx, http.MethodGet, server.URL, nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("build mcp sse request: %w", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}

	client := newHTTPClient()
	resp, err := client.Do(req)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("connect mcp sse: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		connectErr := errorFromResponse(resp)
		_ = resp.Body.Close()
		cancel()
		return nil, connectErr
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		_ = resp.Body.Close()
		cancel()
		return nil, fmt.Errorf("connect mcp sse: content type %q", resp.Header.Get("Content-Type"))
	}

	session := &sseSession{
		url:     server.URL,
		auth:    authorization,
		http:    client,
		timeout: server.timeout(),
		ctx:     sessionCtx,
		cancel:  cancel,
		body:    resp.Body,
		pending: make(map[int64]chan rpcResponse),
		ready:   make(chan struct{}),
	}
	go session.readLoop()

	dialTimeout := server.timeout()
	if dialTimeout > 15*time.Second {
		dialTimeout = 15 * time.Second
	}
	timer := time.NewTimer(dialTimeout)
	defer timer.Stop()

	select {
	case <-session.ready:
		if err := session.failure(); err != nil {
			_ = session.Close()
			return nil, err
		}
		return session, nil
	case <-timer.C:
		_ = session.Close()
		return nil, fmt.Errorf("connect mcp sse: timed out waiting for endpoint")
	case <-ctx.Done():
		_ = session.Close()
		return nil, ctx.Err()
	}
}

func (s *sseSession) readLoop() {
	err := scanSSE(s.body, func(event sseEvent) error {
		switch event.Event {
		case "endpoint":
			endpoint, err := resolveEndpoint(s.url, event.Data)
			if err != nil {
				return err
			}
			s.mu.Lock()
			s.postURL = endpoint
			s.mu.Unlock()
			s.readyOnce.Do(func() { close(s.ready) })
		case "message", "":
			var response rpcResponse
			if err := json.Unmarshal([]byte(event.Data), &response); err != nil {
				return fmt.Errorf("decode mcp sse message: %w", err)
			}
			if response.ID != nil {
				s.deliver(*response.ID, response)
			}
		}
		return nil
	})
	s.fail(err)
}

func (s *sseSession) initialize(ctx context.Context) error {
	if _, err := s.request(ctx, "initialize", initializeParams()); err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	if err := s.notify(ctx, "notifications/initialized"); err != nil {
		return fmt.Errorf("initialized notification: %w", err)
	}
	return nil
}

func (s *sseSession) ListTools(ctx context.Context) ([]toolDefinition, error) {
	var (
		tools   []toolDefinition
		cursor  string
		visited = make(map[string]struct{})
	)
	for page := 0; page < 100; page++ {
		params, err := json.Marshal(map[string]string{"cursor": cursor})
		if err != nil {
			return nil, fmt.Errorf("encode tools/list: %w", err)
		}
		raw, err := s.request(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var result listToolsResult
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &result); err != nil {
				return nil, fmt.Errorf("decode tools/list: %w", err)
			}
		}
		tools = append(tools, result.Tools...)
		if result.NextCursor == "" {
			return tools, nil
		}
		if _, ok := visited[result.NextCursor]; ok {
			return nil, fmt.Errorf("tools/list cursor loop at %q", result.NextCursor)
		}
		visited[result.NextCursor] = struct{}{}
		cursor = result.NextCursor
	}
	return nil, fmt.Errorf("tools/list exceeded 100 pages")
}

func (s *sseSession) CallTool(ctx context.Context, name string, arguments json.RawMessage) (callToolResult, error) {
	if len(arguments) == 0 {
		arguments = json.RawMessage("{}")
	}
	params, err := json.Marshal(callToolParams{Name: name, Arguments: arguments})
	if err != nil {
		return callToolResult{}, fmt.Errorf("encode tools/call: %w", err)
	}
	raw, err := s.request(ctx, "tools/call", params)
	if err != nil {
		return callToolResult{}, err
	}
	if len(raw) == 0 {
		return callToolResult{}, fmt.Errorf("tools/call returned no result")
	}
	var result callToolResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return callToolResult{}, fmt.Errorf("decode tools/call: %w", err)
	}
	return result, nil
}

// request posts one request and waits for its response on the event stream.
func (s *sseSession) request(ctx context.Context, method string, params json.RawMessage) (json.RawMessage, error) {
	s.mu.Lock()
	if s.err != nil {
		err := s.err
		s.mu.Unlock()
		return nil, err
	}
	postURL := s.postURL
	s.nextID++
	id := s.nextID
	ch := make(chan rpcResponse, 1)
	s.pending[id] = ch
	s.mu.Unlock()

	body, err := requestBody(method, params, &id)
	if err != nil {
		s.remove(id)
		return nil, fmt.Errorf("encode %s: %w", method, err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	resp, err := postJSON(reqCtx, s.http, postURL, s.auth, "", body)
	if err != nil {
		s.remove(id)
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		err := errorFromResponse(resp)
		_ = resp.Body.Close()
		s.remove(id)
		return nil, err
	}
	_ = resp.Body.Close()

	select {
	case response, ok := <-ch:
		if !ok {
			return nil, s.failure()
		}
		return unwrap(response, id)
	case <-reqCtx.Done():
		s.remove(id)
		return nil, reqCtx.Err()
	}
}

func (s *sseSession) notify(ctx context.Context, method string) error {
	s.mu.Lock()
	if s.err != nil {
		err := s.err
		s.mu.Unlock()
		return err
	}
	postURL := s.postURL
	s.mu.Unlock()

	body, err := requestBody(method, nil, nil)
	if err != nil {
		return err
	}
	reqCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	resp, err := postJSON(reqCtx, s.http, postURL, s.auth, "", body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return errorFromResponse(resp)
	}
	return nil
}

// Close cancels the event stream and releases the connection.
func (s *sseSession) Close() error {
	s.cancel()
	if s.body != nil {
		_ = s.body.Close()
	}
	return nil
}

func (s *sseSession) deliver(id int64, response rpcResponse) {
	s.mu.Lock()
	ch := s.pending[id]
	delete(s.pending, id)
	s.mu.Unlock()
	if ch != nil {
		ch <- response
		close(ch)
	}
}

func (s *sseSession) remove(id int64) {
	s.mu.Lock()
	delete(s.pending, id)
	s.mu.Unlock()
}

func (s *sseSession) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

func (s *sseSession) fail(err error) {
	if err == nil {
		err = errors.New("mcp event stream closed")
	}
	s.mu.Lock()
	if s.err == nil {
		s.err = err
	}
	for id, ch := range s.pending {
		close(ch)
		delete(s.pending, id)
	}
	s.mu.Unlock()
	s.readyOnce.Do(func() { close(s.ready) })
	s.cancel()
}

// resolveEndpoint resolves the server's message endpoint against the SSE URL.
func resolveEndpoint(baseURL, endpoint string) (string, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("parse mcp sse url: %w", err)
	}
	ref, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("parse mcp sse endpoint: %w", err)
	}
	return base.ResolveReference(ref).String(), nil
}
