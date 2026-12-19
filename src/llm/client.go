// Package llm is a minimal streaming client for an OpenAI-compatible
// /chat/completions endpoint.
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

const maxErrorBody = 2 << 10

// Message is one chat message. ToolCallID is set on tool-result messages.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

// ToolCall is a function call requested by the model.
type ToolCall struct {
	Index    int          `json:"-"`
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall carries the tool name and its raw JSON arguments.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool is a function advertised to the model.
type Tool struct {
	Type     string      `json:"type"`
	Function FunctionDef `json:"function"`
}

// FunctionDef is the name, description, and JSON schema of a tool.
type FunctionDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// Usage is the token accounting the upstream reported for one model call.
// A nil *Usage means the upstream did not report usage.
type Usage struct {
	PromptTokens     int
	CompletionTokens int
	CachedTokens     *int
	ReasoningTokens  *int
}

// Client talks to one upstream endpoint.
type Client struct {
	BaseURL         string
	APIKey          string
	Model           string
	ReasoningEffort string
	HTTP            *http.Client
}

// APIError is an error response from the upstream endpoint.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	if e.StatusCode == 0 {
		return "upstream error: " + e.Message
	}
	return fmt.Sprintf("upstream %d: %s", e.StatusCode, e.Message)
}

type request struct {
	Model           string        `json:"model"`
	Messages        []Message     `json:"messages"`
	Tools           []Tool        `json:"tools,omitempty"`
	Stream          bool          `json:"stream"`
	StreamOptions   streamOptions `json:"stream_options"`
	ReasoningEffort string        `json:"reasoning_effort,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chunkUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// maxTokenCount is the largest value event_usage can store in an INTEGER column.
const maxTokenCount = 1<<31 - 1

func validTokenCount(n int) bool {
	return n >= 0 && n <= maxTokenCount
}

// parseUsage converts the wire usage into Usage, rejecting malformed counts.
func parseUsage(raw *chunkUsage) *Usage {
	if raw == nil || !validTokenCount(raw.PromptTokens) || !validTokenCount(raw.CompletionTokens) {
		return nil
	}
	usage := &Usage{
		PromptTokens:     raw.PromptTokens,
		CompletionTokens: raw.CompletionTokens,
	}
	if raw.PromptTokensDetails != nil && validTokenCount(raw.PromptTokensDetails.CachedTokens) {
		cached := raw.PromptTokensDetails.CachedTokens
		usage.CachedTokens = &cached
	}
	if raw.CompletionTokensDetails != nil && validTokenCount(raw.CompletionTokensDetails.ReasoningTokens) {
		reasoning := raw.CompletionTokensDetails.ReasoningTokens
		usage.ReasoningTokens = &reasoning
	}
	return usage
}

type chunk struct {
	Choices []struct {
		Delta struct {
			Content   string `json:"content"`
			ToolCalls []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *chunkUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// Stream sends the conversation and streams assistant text to onText as it arrives.
// It returns the complete assistant message, including any tool calls requested by the model,
// and the usage reported by the upstream, or nil when none was reported.
func (c *Client) Stream(ctx context.Context, messages []Message, tools []Tool, onText func(string)) (Message, *Usage, error) {
	body, err := json.Marshal(request{
		Model:           c.Model,
		Messages:        messages,
		Tools:           tools,
		Stream:          true,
		StreamOptions:   streamOptions{IncludeUsage: true},
		ReasoningEffort: c.ReasoningEffort,
	})
	if err != nil {
		return Message{}, nil, fmt.Errorf("encode request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Message{}, nil, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+c.APIKey)

	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return Message{}, nil, fmt.Errorf("call upstream: %w", err)
	}
	// Best effort: the body is closed after it has been read.
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		snippet, readErr := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))
		if readErr != nil {
			return Message{}, nil, fmt.Errorf("read upstream error body: %w", readErr)
		}
		return Message{}, nil, &APIError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(snippet))}
	}

	assistant := Message{Role: "assistant"}
	calls := make(map[int]*ToolCall)
	var usage *Usage

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 1<<20)

	var text strings.Builder
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			break
		}

		var event chunk
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			return Message{}, nil, fmt.Errorf("decode stream event: %w", err)
		}
		if event.Error != nil {
			return Message{}, nil, &APIError{Message: event.Error.Message}
		}
		if parsed := parseUsage(event.Usage); parsed != nil {
			usage = parsed
		}

		for _, choice := range event.Choices {
			if choice.Delta.Content != "" {
				text.WriteString(choice.Delta.Content)
				onText(choice.Delta.Content)
			}
			for _, delta := range choice.Delta.ToolCalls {
				call := calls[delta.Index]
				if call == nil {
					call = &ToolCall{Index: delta.Index, Type: "function"}
					calls[delta.Index] = call
				}
				if delta.ID != "" {
					call.ID = delta.ID
				}
				if delta.Type != "" {
					call.Type = delta.Type
				}
				call.Function.Name += delta.Function.Name
				call.Function.Arguments += delta.Function.Arguments
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return Message{}, nil, fmt.Errorf("read stream: %w", err)
	}

	assistant.Content = text.String()
	indexes := make([]int, 0, len(calls))
	for index := range calls {
		indexes = append(indexes, index)
	}
	sort.Ints(indexes)
	for _, index := range indexes {
		call := calls[index]
		if call.ID == "" {
			call.ID = fmt.Sprintf("call_%d", index)
		}
		assistant.ToolCalls = append(assistant.ToolCalls, *call)
	}

	return assistant, usage, nil
}
