package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// streamableFake is a minimal Streamable HTTP MCP server.
type streamableFake struct {
	t       *testing.T
	server  *httptest.Server
	mu      sync.Mutex
	session string
	ready   bool
}

func newStreamableFake(t *testing.T) *streamableFake {
	t.Helper()
	fake := &streamableFake{t: t}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.handle))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *streamableFake) handle(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodDelete {
		w.WriteHeader(http.StatusOK)
		return
	}
	var request rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		f.t.Errorf("decode request: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	if request.Method == "initialize" {
		if got := r.Header.Get("Mcp-Session-Id"); got != "" {
			f.t.Errorf("initialize carried session %q", got)
		}
		f.mu.Lock()
		f.session = "fake-session"
		f.ready = true
		f.mu.Unlock()
		w.Header().Set("Mcp-Session-Id", "fake-session")
		f.writeJSON(w, request.ID, json.RawMessage(`{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"fake","version":"1"}}`))
		return
	}

	f.mu.Lock()
	session, ready := f.session, f.ready
	f.mu.Unlock()
	if !ready {
		http.Error(w, "not initialized", http.StatusBadRequest)
		return
	}
	if got := r.Header.Get("Mcp-Session-Id"); got != session {
		f.t.Errorf("session header %q, want %q", got, session)
	}
	if got := r.Header.Get("MCP-Protocol-Version"); got != protocolVersion {
		f.t.Errorf("protocol header %q, want %q", got, protocolVersion)
	}

	switch request.Method {
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		var params struct {
			Cursor string `json:"cursor"`
		}
		_ = json.Unmarshal(request.Params, &params)
		if params.Cursor == "" {
			f.writeJSON(w, request.ID, json.RawMessage(`{"tools":[{"name":"echo","description":"Echo","inputSchema":{"type":"object","properties":{"text":{"type":"string"}}}}],"nextCursor":"page-2"}`))
			return
		}
		f.writeJSON(w, request.ID, json.RawMessage(`{"tools":[{"name":"fail","inputSchema":{"type":"object"}}]}`))
	case "tools/call":
		var params callToolParams
		if err := json.Unmarshal(request.Params, &params); err != nil {
			f.t.Errorf("decode tools/call: %v", err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		switch params.Name {
		case "echo":
			var args struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(params.Arguments, &args)
			f.writeJSON(w, request.ID, json.RawMessage(fmt.Sprintf(`{"content":[{"type":"text","text":"echo: %s"}],"isError":false}`, args.Text)))
		case "fail":
			f.writeJSON(w, request.ID, json.RawMessage(`{"content":[{"type":"text","text":"boom"}],"isError":true}`))
		case "sse":
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			payload := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"content":[{"type":"text","text":"from sse"}]}}`, *request.ID)
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
		default:
			http.Error(w, "unknown tool", http.StatusNotFound)
		}
	default:
		http.Error(w, "unknown method", http.StatusNotFound)
	}
}

func (f *streamableFake) writeJSON(w http.ResponseWriter, id *int64, result json.RawMessage) {
	response := rpcResponse{JSONRPC: "2.0", ID: id, Result: result}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(response); err != nil {
		f.t.Errorf("encode response: %v", err)
	}
}

func TestStreamableSession(t *testing.T) {
	fake := newStreamableFake(t)
	ctx := context.Background()

	sess, err := newSession(ctx, Server{
		Name:           "test",
		URL:            fake.server.URL,
		Transport:      TransportStreamableHTTP,
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	defer func() { _ = sess.Close() }()

	defs, err := sess.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(defs) != 2 {
		t.Fatalf("ListTools returned %d tools, want 2", len(defs))
	}
	if defs[0].Name != "echo" || defs[1].Name != "fail" {
		t.Fatalf("unexpected tools: %+v", defs)
	}

	result, err := sess.CallTool(ctx, "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil {
		t.Fatalf("CallTool echo: %v", err)
	}
	if len(result.Content) != 1 || result.Content[0].Text != "echo: hi" {
		t.Fatalf("unexpected echo result: %+v", result)
	}

	result, err = sess.CallTool(ctx, "fail", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("CallTool fail: %v", err)
	}
	if !result.IsError {
		t.Fatal("fail tool did not set isError")
	}

	result, err = sess.CallTool(ctx, "sse", json.RawMessage(`{}`))
	if err != nil {
		t.Fatalf("CallTool sse: %v", err)
	}
	if len(result.Content) != 1 || result.Content[0].Text != "from sse" {
		t.Fatalf("unexpected sse result: %+v", result)
	}
}

func TestStreamableSessionTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer server.Close()

	sess := &streamableSession{
		url:     server.URL,
		http:    newHTTPClient(),
		timeout: 50 * time.Millisecond,
	}
	_, err := sess.CallTool(context.Background(), "slow", json.RawMessage(`{}`))
	if err == nil {
		t.Fatal("CallTool succeeded, want a timeout")
	}
}

// sseFake is a minimal legacy HTTP+SSE MCP server.
type sseFake struct {
	t           *testing.T
	server      *httptest.Server
	messages    chan []byte
	token       string
	mu          sync.Mutex
	initialized bool
}

func newSSEFake(t *testing.T) *sseFake {
	t.Helper()
	fake := &sseFake{t: t, messages: make(chan []byte, 16)}
	mux := http.NewServeMux()
	mux.HandleFunc("/sse", fake.handleSSE)
	mux.HandleFunc("/messages/", fake.handleMessages)
	fake.server = httptest.NewServer(mux)
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *sseFake) handleSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		f.t.Error("response writer is not a flusher")
		return
	}
	f.checkToken(r)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, "event: endpoint\ndata: /messages/?session_id=fake\n\n")
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case payload := <-f.messages:
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", payload)
			flusher.Flush()
		}
	}
}

func (f *sseFake) handleMessages(w http.ResponseWriter, r *http.Request) {
	f.checkToken(r)
	var request rpcRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		f.t.Errorf("decode request: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	switch request.Method {
	case "initialize":
		f.mu.Lock()
		f.initialized = true
		f.mu.Unlock()
	case "notifications/initialized":
	default:
		f.mu.Lock()
		initialized := f.initialized
		f.mu.Unlock()
		if !initialized {
			http.Error(w, "not initialized", http.StatusBadRequest)
			return
		}
	}
	w.WriteHeader(http.StatusAccepted)
	if request.ID == nil {
		return
	}
	payload, err := json.Marshal(rpcResponse{
		JSONRPC: "2.0",
		ID:      request.ID,
		Result:  fakeResult(request),
	})
	if err != nil {
		f.t.Errorf("encode response: %v", err)
		return
	}
	f.messages <- payload
}

func (f *sseFake) checkToken(r *http.Request) {
	if f.token == "" {
		return
	}
	if got := r.Header.Get("Authorization"); got != "Bearer "+f.token {
		f.t.Errorf("authorization %q, want token", got)
	}
}

func fakeResult(request rpcRequest) json.RawMessage {
	switch request.Method {
	case "initialize":
		return json.RawMessage(`{"protocolVersion":"2025-06-18","capabilities":{},"serverInfo":{"name":"fake","version":"1"}}`)
	case "tools/list":
		return json.RawMessage(`{"tools":[{"name":"echo","description":"Echo","inputSchema":{"type":"object"}},{"name":"fail","inputSchema":{"type":"object"}}]}`)
	case "tools/call":
		var params callToolParams
		_ = json.Unmarshal(request.Params, &params)
		if params.Name == "fail" {
			return json.RawMessage(`{"content":[{"type":"text","text":"boom"}],"isError":true}`)
		}
		var args struct {
			Text string `json:"text"`
		}
		_ = json.Unmarshal(params.Arguments, &args)
		payload, _ := json.Marshal(map[string]any{
			"content": []map[string]string{{"type": "text", "text": "echo: " + args.Text}},
		})
		return payload
	}
	return json.RawMessage(`{}`)
}

func TestSSESession(t *testing.T) {
	fake := newSSEFake(t)
	fake.token = "secret-token"
	t.Setenv("WC_TEST_MCP_TOKEN", "secret-token")
	ctx := context.Background()

	sess, err := newSession(ctx, Server{
		Name:           "docs",
		URL:            fake.server.URL + "/sse",
		Transport:      TransportSSE,
		TokenEnv:       "WC_TEST_MCP_TOKEN",
		TimeoutSeconds: 5,
	})
	if err != nil {
		t.Fatalf("newSession: %v", err)
	}
	defer func() { _ = sess.Close() }()

	defs, err := sess.ListTools(ctx)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(defs) != 2 {
		t.Fatalf("ListTools returned %d tools, want 2", len(defs))
	}

	result, err := sess.CallTool(ctx, "echo", json.RawMessage(`{"text":"hi"}`))
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if len(result.Content) != 1 || result.Content[0].Text != "echo: hi" {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestSplitSSEData(t *testing.T) {
	stream := strings.NewReader("event: message\ndata: {\"a\":1}\ndata: {\"b\":2}\n\n")
	var events []sseEvent
	if err := scanSSE(stream, func(event sseEvent) error {
		events = append(events, event)
		return nil
	}); err != nil {
		t.Fatalf("scanSSE: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1", len(events))
	}
	if got := events[0].Data; got != "{\"a\":1}\n{\"b\":2}" {
		t.Fatalf("data = %q", got)
	}
}

func TestAuthorization(t *testing.T) {
	t.Setenv("WC_TEST_MCP_TOKEN", "value")
	t.Setenv("WC_TEST_MCP_EMPTY", "")

	tests := []struct {
		name    string
		server  Server
		want    string
		wantErr bool
	}{
		{name: "disabled", server: Server{}, want: ""},
		{name: "bearer default", server: Server{TokenEnv: "WC_TEST_MCP_TOKEN"}, want: "Bearer value"},
		{name: "bearer explicit", server: Server{TokenEnv: "WC_TEST_MCP_TOKEN", Auth: AuthBearer}, want: "Bearer value"},
		{name: "raw", server: Server{TokenEnv: "WC_TEST_MCP_TOKEN", Auth: AuthRaw}, want: "value"},
		{name: "unknown", server: Server{TokenEnv: "WC_TEST_MCP_TOKEN", Auth: "weird"}, wantErr: true},
		{name: "empty env", server: Server{TokenEnv: "WC_TEST_MCP_EMPTY"}, wantErr: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := test.server.authorization()
			if (err != nil) != test.wantErr {
				t.Fatalf("authorization() error = %v, wantErr %v", err, test.wantErr)
			}
			if got != test.want {
				t.Fatalf("authorization() = %q, want %q", got, test.want)
			}
		})
	}
}
