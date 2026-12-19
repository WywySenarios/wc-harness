// Package events renders agent progress as either human text or JSONL.
package events

import (
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"time"
	"unicode/utf8"
)

// maxConsoleArgs bounds tool arguments in console output only.
// The database emitter still receives the full arguments.
const maxConsoleArgs = 500

// Emitter receives the progress of one run.
type Emitter interface {
	// SessionStart reports the session id and model at the start of a run.
	SessionStart(sessionID, model string)
	// AssistantDelta reports a streamed fragment of assistant text.
	AssistantDelta(text string)
	// AssistantMessage reports the final assistant text for one turn.
	AssistantMessage(text string)
	// ToolCall reports a tool invocation.
	ToolCall(id, name, args string)
	// ToolResult reports the outcome of a tool invocation.
	ToolResult(id, name string, startedAt time.Time, exit int, durationMS int64, output string, truncated bool)
	// Error reports a run failure.
	Error(message string)
	// TurnEnd reports why the current harness invocation stopped.
	TurnEnd(reason string)
	// Usage reports the token accounting of one model call.
	// CachedTokens and ReasoningTokens are nil when the upstream did not report them.
	Usage(model string, promptTokens, completionTokens int, cachedTokens, reasoningTokens *int)
}

// New returns a text emitter for "jsonl" and a human emitter otherwise.
func New(mode string, out, log io.Writer) Emitter {
	if mode == "jsonl" {
		return &jsonEmitter{enc: json.NewEncoder(out)}
	}
	return &textEmitter{out: out, log: log}
}

// Multi fans out each event to every non-nil emitter in order.
func Multi(emitters ...Emitter) Emitter {
	filtered := make([]Emitter, 0, len(emitters))
	for _, emitter := range emitters {
		if emitter != nil {
			filtered = append(filtered, emitter)
		}
	}
	return &multiEmitter{emitters: filtered}
}

type multiEmitter struct {
	emitters []Emitter
}

func (e *multiEmitter) SessionStart(sessionID, model string) {
	for _, emitter := range e.emitters {
		emitter.SessionStart(sessionID, model)
	}
}

func (e *multiEmitter) AssistantDelta(text string) {
	for _, emitter := range e.emitters {
		emitter.AssistantDelta(text)
	}
}

func (e *multiEmitter) AssistantMessage(text string) {
	for _, emitter := range e.emitters {
		emitter.AssistantMessage(text)
	}
}

func (e *multiEmitter) ToolCall(id, name, args string) {
	for _, emitter := range e.emitters {
		emitter.ToolCall(id, name, args)
	}
}

func (e *multiEmitter) ToolResult(id, name string, startedAt time.Time, exit int, durationMS int64, output string, truncated bool) {
	for _, emitter := range e.emitters {
		emitter.ToolResult(id, name, startedAt, exit, durationMS, output, truncated)
	}
}

func (e *multiEmitter) Error(message string) {
	for _, emitter := range e.emitters {
		emitter.Error(message)
	}
}

func (e *multiEmitter) TurnEnd(reason string) {
	for _, emitter := range e.emitters {
		emitter.TurnEnd(reason)
	}
}

func (e *multiEmitter) Usage(model string, promptTokens, completionTokens int, cachedTokens, reasoningTokens *int) {
	for _, emitter := range e.emitters {
		emitter.Usage(model, promptTokens, completionTokens, cachedTokens, reasoningTokens)
	}
}

type Record struct {
	Type             string `json:"type"`
	SessionID        string `json:"session_id,omitempty"`
	Model            string `json:"model,omitempty"`
	Text             string `json:"text,omitempty"`
	ID               string `json:"id,omitempty"`
	Name             string `json:"name,omitempty"`
	Args             string `json:"args,omitempty"`
	Exit             *int   `json:"exit,omitempty"`
	DurationMS       int64  `json:"duration_ms,omitempty"`
	Output           string `json:"output,omitempty"`
	Truncated        bool   `json:"truncated,omitempty"`
	Message          string `json:"message,omitempty"`
	Reason           string `json:"reason,omitempty"`
	PromptTokens     int    `json:"prompt_tokens,omitempty"`
	CompletionTokens int    `json:"completion_tokens,omitempty"`
	CachedTokens     *int   `json:"cached_tokens,omitempty"`
	ReasoningTokens  *int   `json:"reasoning_tokens,omitempty"`
}

type jsonEmitter struct {
	mu  sync.Mutex
	enc *json.Encoder
}

func (e *jsonEmitter) emit(value Record) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// Best effort: the event stream has no error channel, so a write failure
	// cannot be reported to the caller.
	_ = e.enc.Encode(value)
}

func (e *jsonEmitter) SessionStart(sessionID, model string) {
	e.emit(Record{Type: "session_start", SessionID: sessionID, Model: model})
}

func (e *jsonEmitter) AssistantDelta(text string) {
	if text == "" {
		return
	}
	e.emit(Record{Type: "assistant_delta", Text: text})
}

func (e *jsonEmitter) AssistantMessage(text string) {
	if text == "" {
		return
	}
	e.emit(Record{Type: "assistant_message", Text: text})
}

func (e *jsonEmitter) ToolCall(id, name, args string) {
	e.emit(Record{Type: "tool_call", ID: id, Name: name, Args: clip(args, maxConsoleArgs)})
}

func (e *jsonEmitter) ToolResult(id, name string, _ time.Time, exit int, durationMS int64, output string, truncated bool) {
	e.emit(Record{
		Type:       "tool_result",
		ID:         id,
		Name:       name,
		Exit:       &exit,
		DurationMS: durationMS,
		Output:     output,
		Truncated:  truncated,
	})
}

func (e *jsonEmitter) Error(message string) {
	e.emit(Record{Type: "error", Message: message})
}

func (e *jsonEmitter) TurnEnd(reason string) {
	e.emit(Record{Type: "turn_end", Reason: reason})
}

func (e *jsonEmitter) Usage(model string, promptTokens, completionTokens int, cachedTokens, reasoningTokens *int) {
	e.emit(Record{
		Type:             "usage",
		Model:            model,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		CachedTokens:     cachedTokens,
		ReasoningTokens:  reasoningTokens,
	})
}

type textEmitter struct {
	out io.Writer
	log io.Writer
}

func (e *textEmitter) SessionStart(string, string) {}

func (e *textEmitter) AssistantDelta(text string) {
	// Best effort: stdout is the process output.
	_, _ = io.WriteString(e.out, text)
}

func (e *textEmitter) AssistantMessage(text string) {
	if text != "" {
		// Best effort: stdout is the process output.
		_, _ = fmt.Fprintln(e.out)
	}
}

func (e *textEmitter) ToolCall(_ string, name, args string) {
	// Best effort: stderr is the process log.
	_, _ = fmt.Fprintf(e.log, "[tool] %s %s\n", name, clip(args, maxConsoleArgs))
}

func (e *textEmitter) ToolResult(_ string, name string, _ time.Time, exit int, durationMS int64, _ string, _ bool) {
	// Best effort: stderr is the process log.
	_, _ = fmt.Fprintf(e.log, "[tool] %s exit %d (%s)\n", name, exit, (time.Duration(durationMS) * time.Millisecond).Round(time.Millisecond))
}

func (e *textEmitter) Error(message string) {
	// Best effort: stderr is the process log.
	_, _ = fmt.Fprintf(e.log, "wc-harness: %s\n", message)
}

func (e *textEmitter) TurnEnd(string) {}

func (e *textEmitter) Usage(string, int, int, *int, *int) {}

// clip cuts s to at most limit bytes without splitting a UTF-8 rune.
func clip(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}
