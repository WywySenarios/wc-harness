package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	// protocolVersion is pinned and negotiated by the server during initialize.
	protocolVersion = "2025-06-18"
	clientName      = "wc-harness"
	clientVersion   = "dev"
	maxErrorBody    = 2 << 10
	maxResponseBody = 8 << 20
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("mcp error %d: %s", e.Code, e.Message)
}

type toolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

type listToolsResult struct {
	Tools      []toolDefinition `json:"tools"`
	NextCursor string           `json:"nextCursor"`
}

type callToolResult struct {
	Content           []contentBlock  `json:"content"`
	StructuredContent json.RawMessage `json:"structuredContent,omitempty"`
	IsError           bool            `json:"isError"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

type callToolParams struct {
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

// session is one initialized MCP connection. Implementations are the
// Streamable HTTP and legacy SSE transports.
type session interface {
	ListTools(ctx context.Context) ([]toolDefinition, error)
	CallTool(ctx context.Context, name string, arguments json.RawMessage) (callToolResult, error)
	Close() error
}

// newSession dials and initializes one server.
func newSession(ctx context.Context, server Server) (session, error) {
	authorization, err := server.authorization()
	if err != nil {
		return nil, err
	}
	switch server.Transport {
	case "", TransportStreamableHTTP:
		return dialStreamable(ctx, server, authorization)
	case TransportSSE:
		sess, err := dialSSE(ctx, server, authorization)
		if err != nil {
			return nil, err
		}
		if err := sess.initialize(ctx); err != nil {
			_ = sess.Close()
			return nil, err
		}
		return sess, nil
	default:
		return nil, fmt.Errorf("unknown mcp transport %q", server.Transport)
	}
}

func initializeParams() json.RawMessage {
	params, err := json.Marshal(map[string]any{
		"protocolVersion": protocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo": map[string]string{
			"name":    clientName,
			"version": clientVersion,
		},
	})
	if err != nil {
		// The value is a fixed map of strings; encoding cannot fail.
		panic(fmt.Sprintf("encode initialize params: %v", err))
	}
	return params
}

// requestBody encodes one JSON-RPC request.
func requestBody(method string, params json.RawMessage, id *int64) ([]byte, error) {
	return json.Marshal(rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params})
}

// readResponse decodes one JSON-RPC response body.
func readResponse(body io.Reader, id int64) (json.RawMessage, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxResponseBody))
	if err != nil {
		return nil, fmt.Errorf("read mcp response: %w", err)
	}
	var response rpcResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, fmt.Errorf("decode mcp response: %w", err)
	}
	return unwrap(response, id)
}

// unwrap checks the response id and error.
func unwrap(response rpcResponse, id int64) (json.RawMessage, error) {
	if response.ID != nil && *response.ID != id {
		return nil, fmt.Errorf("mcp: response id %d, want %d", *response.ID, id)
	}
	if response.Error != nil {
		return nil, response.Error
	}
	return response.Result, nil
}

// sseEvent is one dispatched server-sent event.
type sseEvent struct {
	Event string
	Data  string
}

// scanSSE reads events until fn returns an error or the stream ends.
func scanSSE(body io.Reader, fn func(sseEvent) error) error {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 0, 64<<10), maxResponseBody)

	var event, data strings.Builder
	dispatch := func() error {
		if data.Len() == 0 {
			event.Reset()
			return nil
		}
		name := event.String()
		payload := strings.TrimSuffix(data.String(), "\n")
		event.Reset()
		data.Reset()
		return fn(sseEvent{Event: name, Data: payload})
	}

	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			if err := dispatch(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event.WriteString(value)
		case "data":
			data.WriteString(value)
			data.WriteByte('\n')
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read mcp event stream: %w", err)
	}
	return dispatch()
}

// readSSEResponse reads frames until the response with id arrives.
func readSSEResponse(body io.Reader, id int64) (json.RawMessage, error) {
	var (
		result json.RawMessage
		found  bool
	)
	err := scanSSE(body, func(event sseEvent) error {
		if event.Event != "message" && event.Event != "" {
			return nil
		}
		var response rpcResponse
		if err := json.Unmarshal([]byte(event.Data), &response); err != nil {
			return fmt.Errorf("decode mcp sse response: %w", err)
		}
		if response.ID == nil || *response.ID != id {
			return nil
		}
		payload, err := unwrap(response, id)
		if err != nil {
			return err
		}
		result = payload
		found = true
		return errStopSSE
	})
	if err != nil && !isStopSSE(err) {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("mcp: event stream ended before response %d", id)
	}
	return result, nil
}

// errStopSSE stops frame scanning once the matching response is found.
var errStopSSE = &stopSSE{}

type stopSSE struct{}

func (*stopSSE) Error() string { return "stop mcp event stream" }

func isStopSSE(err error) bool {
	_, ok := err.(*stopSSE)
	return ok
}

// newHTTPClient returns the client shared by both transports. Timeouts are per
// request through contexts, and SSE connections are long-lived, so the client
// itself has no timeout.
func newHTTPClient() *http.Client {
	return &http.Client{}
}

// postJSON sends one request and returns the raw 2xx response.
func postJSON(ctx context.Context, client *http.Client, url, authorization, sessionID string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("build mcp request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
		req.Header.Set("MCP-Protocol-Version", protocolVersion)
	}
	return client.Do(req)
}

// errorFromResponse turns a non-2xx response into an error with a bounded body.
func errorFromResponse(resp *http.Response) error {
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
	return fmt.Errorf("mcp %s: %s", resp.Status, strings.TrimSpace(string(snippet)))
}
