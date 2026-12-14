package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// streamableSession speaks JSON-RPC over the Streamable HTTP transport (one POST per message, JSON or SSE response body).
type streamableSession struct {
	url     string
	auth    string
	http    *http.Client
	timeout time.Duration
	session string
	nextID  int64
}

func dialStreamable(ctx context.Context, server Server, authorization string) (*streamableSession, error) {
	session := &streamableSession{
		url:     server.URL,
		auth:    authorization,
		http:    newHTTPClient(),
		timeout: server.timeout(),
	}
	if err := session.initialize(ctx); err != nil {
		return nil, err
	}
	return session, nil
}

func (s *streamableSession) initialize(ctx context.Context) error {
	id := s.newID()
	if _, err := s.request(ctx, "initialize", initializeParams(), &id); err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	if err := s.notify(ctx, "notifications/initialized"); err != nil {
		return fmt.Errorf("initialized notification: %w", err)
	}
	return nil
}

func (s *streamableSession) newID() int64 {
	s.nextID++
	return s.nextID
}

// request sends one request and returns its result.
func (s *streamableSession) request(ctx context.Context, method string, params json.RawMessage, id *int64) (json.RawMessage, error) {
	body, err := requestBody(method, params, id)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", method, err)
	}

	ctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	resp, err := postJSON(ctx, s.http, s.url, s.auth, s.session, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, errorFromResponse(resp)
	}
	if value := resp.Header.Get("Mcp-Session-Id"); value != "" {
		s.session = value
	}
	if id == nil {
		return nil, nil
	}
	if resp.StatusCode == http.StatusAccepted {
		return nil, fmt.Errorf("%s: no response body", method)
	}

	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return readSSEResponse(resp.Body, *id)
	}
	return readResponse(resp.Body, *id)
}

// notify sends a notification. Servers normally answer 202 with no body.
func (s *streamableSession) notify(ctx context.Context, method string) error {
	_, err := s.request(ctx, method, nil, nil)
	return err
}

// ListTools walks the tools/list cursor pages.
func (s *streamableSession) ListTools(ctx context.Context) ([]toolDefinition, error) {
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
		id := s.newID()
		raw, err := s.request(ctx, "tools/list", params, &id)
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

// CallTool invokes one tool.
func (s *streamableSession) CallTool(ctx context.Context, name string, arguments json.RawMessage) (callToolResult, error) {
	if len(arguments) == 0 {
		arguments = json.RawMessage("{}")
	}
	params, err := json.Marshal(callToolParams{Name: name, Arguments: arguments})
	if err != nil {
		return callToolResult{}, fmt.Errorf("encode tools/call: %w", err)
	}
	id := s.newID()
	raw, err := s.request(ctx, "tools/call", params, &id)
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

// Close ends the server-side session. It is best effort.
func (s *streamableSession) Close() error {
	if s.session == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, s.url, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Mcp-Session-Id", s.session)
	req.Header.Set("MCP-Protocol-Version", protocolVersion)
	if s.auth != "" {
		req.Header.Set("Authorization", s.auth)
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil
	}
	_ = resp.Body.Close()
	return nil
}
