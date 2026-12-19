package llm_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/WywySenarios/wc-harness/src/llm"
)

type wireRequest struct {
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

func sseServer(t *testing.T, lines []string, gotRequest *wireRequest) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if gotRequest != nil {
			if err := json.NewDecoder(r.Body).Decode(gotRequest); err != nil {
				t.Errorf("decode request: %v", err)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, line := range lines {
			if _, err := fmt.Fprintf(w, "data: %s\n\n", line); err != nil {
				t.Errorf("write chunk: %v", err)
			}
		}
	}))
}

func TestStreamRequestsAndParsesUsage(t *testing.T) {
	var request wireRequest
	server := sseServer(t, []string{
		`{"choices":[{"delta":{"content":"ex-answer"}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":12,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":2},"completion_tokens_details":{"reasoning_tokens":1}}}`,
		`[DONE]`,
	}, &request)
	defer server.Close()

	client := &llm.Client{BaseURL: server.URL, Model: "ex-model"}
	var streamed string
	message, usage, err := client.Stream(context.Background(), nil, nil, func(text string) {
		streamed += text
	})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if !request.StreamOptions.IncludeUsage {
		t.Error("stream_options.include_usage = false, want true")
	}
	if message.Content != "ex-answer" || streamed != "ex-answer" {
		t.Errorf("content = %q streamed = %q, want ex-answer", message.Content, streamed)
	}
	if usage == nil {
		t.Fatal("usage = nil, want parsed usage")
	}
	if usage.PromptTokens != 12 || usage.CompletionTokens != 5 {
		t.Errorf("usage = %+v, want prompt 12 completion 5", *usage)
	}
	if usage.CachedTokens == nil || *usage.CachedTokens != 2 {
		t.Errorf("cached_tokens = %v, want 2", usage.CachedTokens)
	}
	if usage.ReasoningTokens == nil || *usage.ReasoningTokens != 1 {
		t.Errorf("reasoning_tokens = %v, want 1", usage.ReasoningTokens)
	}
}

func TestStreamWithoutUsageReportsNil(t *testing.T) {
	server := sseServer(t, []string{
		`{"choices":[{"delta":{"content":"ex-answer"}}]}`,
		`[DONE]`,
	}, nil)
	defer server.Close()

	client := &llm.Client{BaseURL: server.URL, Model: "ex-model"}
	message, usage, err := client.Stream(context.Background(), nil, nil, func(string) {})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if message.Content != "ex-answer" {
		t.Errorf("content = %q, want ex-answer", message.Content)
	}
	if usage != nil {
		t.Errorf("usage = %+v, want nil", *usage)
	}
}

func TestStreamRejectsNegativeUsage(t *testing.T) {
	server := sseServer(t, []string{
		`{"choices":[],"usage":{"prompt_tokens":-1,"completion_tokens":5}}`,
		`[DONE]`,
	}, nil)
	defer server.Close()

	client := &llm.Client{BaseURL: server.URL, Model: "ex-model"}
	_, usage, err := client.Stream(context.Background(), nil, nil, func(string) {})
	if err != nil {
		t.Fatalf("Stream: %v", err)
	}
	if usage != nil {
		t.Errorf("usage = %+v, want nil for negative prompt_tokens", *usage)
	}
}
