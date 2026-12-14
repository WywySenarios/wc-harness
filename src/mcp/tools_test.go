package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/WywySenarios/wc-harness/src/tools"
)

func TestToolName(t *testing.T) {
	tests := []struct {
		server string
		tool   string
		want   string
		ok     bool
	}{
		{server: "wywy-docs", tool: "get_doc", want: "wywy-docs_get_doc", ok: true},
		{server: "my server", tool: "a.b", want: "my_server_a_b", ok: true},
		{server: "s", tool: strings.Repeat("x", 64), ok: false},
		{server: "", tool: "", ok: false},
	}
	for _, test := range tests {
		got, ok := toolName(test.server, test.tool)
		if ok != test.ok {
			t.Errorf("toolName(%q, %q) ok = %v, want %v", test.server, test.tool, ok, test.ok)
			continue
		}
		if ok && got != test.want {
			t.Errorf("toolName(%q, %q) = %q, want %q", test.server, test.tool, got, test.want)
		}
	}
}

func TestBuildToolsFilters(t *testing.T) {
	existing, err := tools.New(nil, tools.Tool{
		Name:       "test_collide",
		Parameters: json.RawMessage(`{"type":"object"}`),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	defs := []toolDefinition{
		{Name: "echo", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "collide", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "missing"},
		{Name: "echo", InputSchema: json.RawMessage(`{"type":"object"}`)},
	}
	seen := make(map[string]struct{})

	got := buildTools(context.Background(), Server{Name: "test"}, nil, defs, existing, seen, nil)
	if len(got) != 1 {
		t.Fatalf("buildTools returned %d tools, want 1: %+v", len(got), got)
	}
	if got[0].Name != "test_echo" {
		t.Fatalf("tool name = %q, want test_echo", got[0].Name)
	}
	if got[0].Exec == nil {
		t.Fatal("tool has no executor")
	}
}

func TestMapResult(t *testing.T) {
	started := time.Now()

	result := mapResult(callToolResult{
		Content: []contentBlock{{Type: "text", Text: "hello"}},
	}, started)
	if result.ExitCode != 0 || result.Stdout != "hello\n" {
		t.Fatalf("text result = %+v", result)
	}

	result = mapResult(callToolResult{
		Content: []contentBlock{{Type: "text", Text: "boom"}},
		IsError: true,
	}, started)
	if result.ExitCode != 1 || result.Stdout != "" || result.Stderr != "boom\n" {
		t.Fatalf("error result = %+v", result)
	}

	result = mapResult(callToolResult{
		Content: []contentBlock{{Type: "image"}},
	}, started)
	if !strings.Contains(result.Stdout, "[image content omitted]") {
		t.Fatalf("non-text result = %+v", result)
	}

	result = mapResult(callToolResult{
		StructuredContent: json.RawMessage(`{"answer":42}`),
	}, started)
	if !strings.Contains(result.Stdout, `{"answer":42}`) {
		t.Fatalf("structured result = %+v", result)
	}
}

func TestDiscoverEndToEnd(t *testing.T) {
	fake := newStreamableFake(t)
	cfg := &Config{Servers: []Server{{
		Name:           "test",
		URL:            fake.server.URL,
		Transport:      TransportStreamableHTTP,
		TimeoutSeconds: 5,
	}}}

	discovered, closer, err := Discover(context.Background(), cfg, nil, nil, "", nil)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer func() { _ = closer.Close() }()

	registry, err := tools.New(nil, discovered...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if registry.Len() != 2 {
		t.Fatalf("registry has %d tools, want 2", registry.Len())
	}

	tool, ok := registry.Lookup("test_echo")
	if !ok {
		t.Fatal("test_echo is missing")
	}
	result, err := tool.Run(context.Background(), "", `{"text":"hi"}`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.ExitCode != 0 || result.Stdout != "echo: hi\n" {
		t.Fatalf("result = %+v", result)
	}

	tool, ok = registry.Lookup("test_fail")
	if !ok {
		t.Fatal("test_fail is missing")
	}
	result, err = tool.Run(context.Background(), "", `{}`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.ExitCode != 1 || result.Stderr != "boom\n" {
		t.Fatalf("error result = %+v", result)
	}
}

func TestDiscoverFailsUnreachable(t *testing.T) {
	cfg := &Config{Servers: []Server{{
		Name:           "dead",
		URL:            "http://127.0.0.1:1",
		Transport:      TransportStreamableHTTP,
		TimeoutSeconds: 1,
	}}}

	var reports []Report
	discovered, closer, err := Discover(context.Background(), cfg, nil, nil, "", func(result Report) {
		reports = append(reports, result)
	})
	if err == nil {
		t.Fatal("Discover succeeded, want an error")
	}
	if discovered != nil || closer != nil {
		t.Fatalf("Discover returned tools=%v closer=%v on failure", discovered, closer)
	}
	if len(reports) != 1 || reports[0].Connected || reports[0].Err == nil {
		t.Fatalf("reports = %+v, want one failed report", reports)
	}
}

func TestDiscoverReportsConnected(t *testing.T) {
	fake := newStreamableFake(t)
	cfg := &Config{Servers: []Server{{
		Name:           "test",
		URL:            fake.server.URL,
		Transport:      TransportStreamableHTTP,
		TimeoutSeconds: 5,
	}}}

	var reports []Report
	_, closer, err := Discover(context.Background(), cfg, nil, nil, "", func(result Report) {
		reports = append(reports, result)
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	defer func() { _ = closer.Close() }()

	if len(reports) != 1 {
		t.Fatalf("got %d reports, want 1", len(reports))
	}
	if !reports[0].Connected || reports[0].ToolCount != 2 || reports[0].Err != nil {
		t.Fatalf("report = %+v", reports[0])
	}
	if len(reports[0].Tools) != 2 || reports[0].Tools[0] != "test_echo" || reports[0].Tools[1] != "test_fail" {
		t.Fatalf("tools = %v", reports[0].Tools)
	}
	if reports[0].Duration <= 0 {
		t.Fatalf("duration = %v, want positive", reports[0].Duration)
	}
}
