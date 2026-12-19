package agent_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/WywySenarios/wc-harness/src/agent"
	"github.com/WywySenarios/wc-harness/src/llm"
	"github.com/WywySenarios/wc-harness/src/tools"
)

// fakeClient records the conversation and answers with one configured message.
type fakeClient struct {
	message  llm.Message
	usage    *llm.Usage
	messages []llm.Message
}

func (f *fakeClient) Stream(_ context.Context, messages []llm.Message, _ []llm.Tool, onText func(string)) (llm.Message, *llm.Usage, error) {
	f.messages = append(f.messages, messages...)
	onText(f.message.Content)
	return f.message, f.usage, nil
}

// emitted is one recorded emitter call.
type emitted struct {
	method           string
	text             string
	model            string
	promptTokens     int
	completionTokens int
}

// fakeEmitter records the events the agent emits.
type fakeEmitter struct {
	calls []emitted
}

func (f *fakeEmitter) SessionStart(string, string) {}

func (f *fakeEmitter) AssistantDelta(text string) {
	f.calls = append(f.calls, emitted{method: "assistant_delta", text: text})
}

func (f *fakeEmitter) AssistantMessage(text string) {
	f.calls = append(f.calls, emitted{method: "assistant_message", text: text})
}

func (f *fakeEmitter) ToolCall(string, string, string) {}

func (f *fakeEmitter) ToolResult(string, string, time.Time, int, int64, string, bool) {}

func (f *fakeEmitter) Error(string) {}

func (f *fakeEmitter) TurnEnd(string) {}

func (f *fakeEmitter) Usage(model string, promptTokens, completionTokens int, _, _ *int) {
	f.calls = append(f.calls, emitted{
		method:           "usage",
		model:            model,
		promptTokens:     promptTokens,
		completionTokens: completionTokens,
	})
}

// TestRunEmitsAnswer proves Run sends the prompt to the client and emits the
// streamed answer followed by the final message.
func TestRunEmitsAnswer(t *testing.T) {
	const (
		prompt = "ex-prompt"
		answer = "ex-answer"
	)
	client := &fakeClient{message: llm.Message{Role: "assistant", Content: answer}}
	emitter := &fakeEmitter{}
	runner := &agent.Agent{
		Client:       client,
		Tools:        &tools.Registry{},
		SystemPrompt: "ex-system",
		MaxTurns:     1,
		Out:          io.Discard,
		Log:          io.Discard,
		Events:       emitter,
	}

	history := []llm.Message{{Role: "user", Content: prompt}}
	if err := runner.Run(context.Background(), history); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(client.messages) != 2 {
		t.Fatalf("messages = %d, want 2", len(client.messages))
	}
	if client.messages[0].Role != "system" {
		t.Errorf("first role = %q, want system", client.messages[0].Role)
	}
	if client.messages[0].Content != "ex-system" {
		t.Errorf("system prompt = %q, want ex-system", client.messages[0].Content)
	}
	if client.messages[1].Content != prompt {
		t.Errorf("user prompt = %q, want %q", client.messages[1].Content, prompt)
	}
	if len(emitter.calls) != 2 {
		t.Fatalf("emitted = %d, want 2", len(emitter.calls))
	}
	if emitter.calls[0].method != "assistant_delta" || emitter.calls[0].text != answer {
		t.Errorf("first event = %+v, want assistant_delta %q", emitter.calls[0], answer)
	}
	if emitter.calls[1].method != "assistant_message" || emitter.calls[1].text != answer {
		t.Errorf("second event = %+v, want assistant_message %q", emitter.calls[1], answer)
	}
}

// TestRunEmitsUsage proves Run reports the model's usage after the assistant message.
func TestRunEmitsUsage(t *testing.T) {
	const (
		model      = "ex-model"
		wantPrompt = 12
		wantOutput = 5
	)
	client := &fakeClient{
		message: llm.Message{Role: "assistant", Content: "ex-answer"},
		usage:   &llm.Usage{PromptTokens: wantPrompt, CompletionTokens: wantOutput},
	}
	emitter := &fakeEmitter{}
	runner := &agent.Agent{
		Client:       client,
		Tools:        &tools.Registry{},
		SystemPrompt: "ex-system",
		MaxTurns:     1,
		Out:          io.Discard,
		Log:          io.Discard,
		Events:       emitter,
		Model:        model,
	}

	if err := runner.Run(context.Background(), []llm.Message{{Role: "user", Content: "ex-prompt"}}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(emitter.calls) != 3 {
		t.Fatalf("emitted = %d, want 3", len(emitter.calls))
	}
	got := emitter.calls[2]
	if got.method != "usage" || got.model != model || got.promptTokens != wantPrompt || got.completionTokens != wantOutput {
		t.Errorf("third event = %+v, want usage %s prompt %d completion %d", got, model, wantPrompt, wantOutput)
	}
}
