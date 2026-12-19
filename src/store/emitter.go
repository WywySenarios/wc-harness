package store

import (
	"context"
	"sync"
	"time"
)

// callRef ties a provider tool-call id to its persisted events row.
type callRef struct {
	eventID int64
}

// Emitter persists every event and records the first write error.
type Emitter struct {
	ctx       context.Context
	store     *Store
	sessionID string
	agent     string

	mu       sync.Mutex
	seq      int
	firstErr error
	calls    map[string]callRef
}

// NewEmitter returns an emitter that inserts events for sessionID.
// It will initialize itself with the session's existing data.
func NewEmitter(ctx context.Context, store *Store, sessionID string) *Emitter {
	e := &Emitter{
		ctx:       ctx,
		store:     store,
		sessionID: sessionID,
		calls:     make(map[string]callRef),
	}
	seqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	seq, err := store.StartingSeq(seqCtx, sessionID)
	if err != nil {
		e.firstErr = err
		return e
	}
	e.seq = seq
	return e
}

// SetAgent records the agent used for this turn.
func (e *Emitter) SetAgent(agent string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.agent = agent
}

// Err returns the first persistence error, if any.
func (e *Emitter) Err() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.firstErr
}

// CallEventID returns the events.id persisted for a provider tool-call id.
func (e *Emitter) CallEventID(callID string) (int64, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ref, ok := e.calls[callID]
	return ref.eventID, ok
}

func (e *Emitter) appendEvent(event Event) (int64, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.firstErr != nil {
		return 0, e.firstErr
	}
	if event.Type == "turn_end" {
		event.Agent = e.agent
	}
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	id, err := e.store.AppendEvent(ctx, e.sessionID, e.seq, event)
	if err != nil {
		e.firstErr = err
		return 0, err
	}
	e.seq++
	return id, nil
}

// SessionStart is console-only: the sessions row already carries the model.
func (e *Emitter) SessionStart(string, string) {}

func (e *Emitter) AssistantDelta(text string) {
	if text == "" {
		return
	}
	_, _ = e.appendEvent(Event{Type: "assistant_delta", Text: text})
}

func (e *Emitter) AssistantMessage(text string) {
	if text == "" {
		return
	}
	_, _ = e.appendEvent(Event{Type: "assistant_message", Text: text})
}

func (e *Emitter) ToolCall(id, name, args string) {
	eventID, err := e.appendEvent(Event{
		Type:      "tool_call",
		CallID:    id,
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		return
	}
	e.mu.Lock()
	e.calls[id] = callRef{eventID: eventID}
	e.mu.Unlock()

	// Record the requested input. Invalid arguments produce no row; the tool
	// reports the usage error in its result.
	ctx, cancel := context.WithTimeout(e.ctx, 5*time.Second)
	defer cancel()
	_ = e.store.RecordToolInput(ctx, eventID, name, args)
}

func (e *Emitter) ToolResult(id, _ string, startedAt time.Time, exit int, durationMS int64, output string, truncated bool) {
	e.mu.Lock()
	ref, ok := e.calls[id]
	e.mu.Unlock()
	if !ok {
		return
	}
	_, _ = e.appendEvent(Event{
		Type:        "tool_result",
		CallEventID: ref.eventID,
		StartedAt:   startedAt,
		ExitCode:    exit,
		DurationMS:  durationMS,
		Output:      output,
		Truncated:   truncated,
	})
}

func (e *Emitter) Error(message string) {
	_, _ = e.appendEvent(Event{Type: "error", Message: message})
}

func (e *Emitter) TurnEnd(reason string) {
	_, _ = e.appendEvent(Event{Type: "turn_end", Reason: reason})
}

func (e *Emitter) Usage(model string, promptTokens, completionTokens int, cachedTokens, reasoningTokens *int) {
	_, _ = e.appendEvent(Event{
		Type:             "usage",
		Model:            model,
		PromptTokens:     promptTokens,
		CompletionTokens: completionTokens,
		CachedTokens:     cachedTokens,
		ReasoningTokens:  reasoningTokens,
	})
}
