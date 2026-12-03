package store

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/WywySenarios/wc-harness/src/events"
)

// Emitter persists every event and records the first write error.
type Emitter struct {
	ctx       context.Context
	store     *Store
	sessionID string

	mu       sync.Mutex
	seq      int
	firstErr error
}

// NewEmitter returns an emitter that inserts events for sessionID.
func NewEmitter(ctx context.Context, store *Store, sessionID string) *Emitter {
	return &Emitter{ctx: ctx, store: store, sessionID: sessionID}
}

// Err returns the first persistence error, if any.
func (e *Emitter) Err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.firstErr
}

func (e *Emitter) emit(record events.Record) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.firstErr != nil {
		return
	}
	payload, err := json.Marshal(record)
	if err != nil {
		e.firstErr = err
		return
	}
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	if err := e.store.AppendEvent(ctx, e.sessionID, e.seq, record.Type, payload); err != nil {
		e.firstErr = err
		return
	}
	e.seq++
}

func (e *Emitter) SessionStart(sessionID, model string) {
	e.emit(events.Record{Type: "session_start", SessionID: sessionID, Model: model})
}

func (e *Emitter) AssistantDelta(text string) {
	if text == "" {
		return
	}
	e.emit(events.Record{Type: "assistant_delta", Text: text})
}

func (e *Emitter) AssistantMessage(text string) {
	if text == "" {
		return
	}
	e.emit(events.Record{Type: "assistant_message", Text: text})
}

func (e *Emitter) ToolCall(id, name, args string) {
	e.emit(events.Record{Type: "tool_call", ID: id, Name: name, Args: args})
}

func (e *Emitter) ToolResult(id, name string, exit int, durationMS int64, output string, truncated bool) {
	e.emit(events.Record{
		Type:       "tool_result",
		ID:         id,
		Name:       name,
		Exit:       &exit,
		DurationMS: durationMS,
		Output:     output,
		Truncated:  truncated,
	})
}

func (e *Emitter) Error(message string) {
	e.emit(events.Record{Type: "error", Message: message})
}

func (e *Emitter) SessionEnd(ok bool) {
	e.emit(events.Record{Type: "session_end", OK: &ok})
}
