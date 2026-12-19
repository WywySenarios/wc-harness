// Package agent runs the model/tool loop.
package agent

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/WywySenarios/wc-harness/src/events"
	"github.com/WywySenarios/wc-harness/src/llm"
	"github.com/WywySenarios/wc-harness/src/tools"
	wclog "github.com/WywySenarios/wc-log/log"
)

const (
	maxToolContent  = 32 << 10
	maxEventContent = 4 << 10
)

// StreamingClient is the model transport the agent needs.
type StreamingClient interface {
	Stream(ctx context.Context, messages []llm.Message, tools []llm.Tool, onText func(string)) (llm.Message, *llm.Usage, error)
}

// MaxTurnsError reports that the loop hit its turn limit without a final answer.
type MaxTurnsError struct {
	MaxTurns int
}

func (e *MaxTurnsError) Error() string {
	return fmt.Sprintf("reached %d turns without a final answer", e.MaxTurns)
}

// Agent drives one conversation against one tool registry.
type Agent struct {
	Client       StreamingClient
	Tools        *tools.Registry
	Workspace    string
	SystemPrompt string
	MaxTurns     int
	Out          io.Writer
	Log          io.Writer
	Events       events.Emitter
	// Logger, when non-nil, records a tool.exec span per tool call and a
	// correlated structured log line. Telemetry is optional.
	Logger    *wclog.Logger
	SessionID string
	// Model is the model id recorded on usage events.
	Model string
}

// emitter returns the configured emitter, defaulting to text output.
func (a *Agent) emitter() events.Emitter {
	if a.Events == nil {
		a.Events = events.New("text", a.Out, a.Log)
	}
	return a.Events
}

// Run the agent loop until the model answers without a tool call.
func (a *Agent) Run(ctx context.Context, history []llm.Message) error {
	emit := a.emitter()
	messages := make([]llm.Message, 0, len(history)+1)
	messages = append(messages, llm.Message{Role: "system", Content: a.SystemPrompt})
	messages = append(messages, history...)

	for turn := 0; turn < a.MaxTurns; turn++ {
		message, usage, err := a.Client.Stream(ctx, messages, a.Tools.Schemas(), func(text string) {
			emit.AssistantDelta(text)
		})
		if err != nil {
			return err
		}
		emit.AssistantMessage(message.Content)
		if usage != nil {
			emit.Usage(a.Model, usage.PromptTokens, usage.CompletionTokens, usage.CachedTokens, usage.ReasoningTokens)
		}
		messages = append(messages, message)

		if len(message.ToolCalls) == 0 {
			return nil
		}

		for _, call := range message.ToolCalls {
			content, err := a.execute(ctx, call)
			if err != nil {
				return err
			}
			messages = append(messages, llm.Message{
				Role:       "tool",
				ToolCallID: call.ID,
				Content:    content,
			})
		}
	}

	return &MaxTurnsError{MaxTurns: a.MaxTurns}
}

func (a *Agent) execute(ctx context.Context, call llm.ToolCall) (string, error) {
	emit := a.emitter()
	// The console emitters clip this; the database keeps the full arguments.
	emit.ToolCall(call.ID, call.Function.Name, call.Function.Arguments)

	started := time.Now()
	var (
		exitCode  = -1
		outputLen int
		truncated bool
		runErr    error
	)
	ctx, span := a.startToolSpan(ctx, call)
	defer func() {
		a.finishToolSpan(ctx, span, call, started, exitCode, outputLen, truncated, runErr)
	}()
	ctx = tools.WithCallID(ctx, call.ID)

	tool, ok := a.Tools.Lookup(call.Function.Name)
	if !ok {
		span.SetAttributes(attribute.Bool("tool.found", false))
		message := fmt.Sprintf("error: unknown tool %q", call.Function.Name)
		emit.ToolResult(call.ID, call.Function.Name, time.Now(), -1, 0, message, false)
		return message, nil
	}
	span.SetAttributes(attribute.Bool("tool.found", true))

	result, err := tool.Run(ctx, a.Workspace, call.Function.Arguments)
	if err != nil {
		if ctx.Err() != nil {
			runErr = ctx.Err()
			return "", runErr
		}
		runErr = err
		message := "error: " + err.Error()
		emit.ToolResult(call.ID, tool.Name, time.Now(), -1, 0, message, false)
		return message, nil
	}

	rendered := renderResult(result)
	outputLen = len(rendered)
	truncated = len(rendered) > maxEventContent || result.Truncated
	exitCode = result.ExitCode
	emit.ToolResult(call.ID, tool.Name, result.StartedAt, result.ExitCode, result.Duration.Milliseconds(), truncate(rendered, maxEventContent), truncated)

	return truncate(rendered, maxToolContent), nil
}

// startToolSpan opens the tool.exec span, or returns the context's existing
// span when telemetry is disabled.
func (a *Agent) startToolSpan(ctx context.Context, call llm.ToolCall) (context.Context, trace.Span) {
	if a.Logger == nil {
		return ctx, trace.SpanFromContext(ctx)
	}
	attrs := []attribute.KeyValue{
		attribute.String("tool.name", call.Function.Name),
		attribute.String("tool.call_id", call.ID),
	}
	if a.SessionID != "" {
		attrs = append(attrs, attribute.String("session.id", a.SessionID))
	}
	return a.Logger.Tracer("wc-harness").Start(ctx, "tool.exec", trace.WithAttributes(attrs...))
}

// finishToolSpan records the outcome on the span, emits the correlated log
// line, and ends the span. It is safe to call with the no-op span.
func (a *Agent) finishToolSpan(ctx context.Context, span trace.Span, call llm.ToolCall, started time.Time, exitCode, outputLen int, truncated bool, runErr error) {
	elapsed := time.Since(started)
	span.SetAttributes(
		attribute.Int("tool.exit_code", exitCode),
		attribute.Int64("tool.duration_ms", elapsed.Milliseconds()),
		attribute.Int("tool.output_bytes", outputLen),
		attribute.Bool("tool.truncated", truncated),
	)
	switch {
	case runErr != nil:
		span.RecordError(runErr)
		span.SetStatus(codes.Error, runErr.Error())
	case exitCode != 0:
		span.SetStatus(codes.Error, "tool exited non-zero")
	}

	if a.Logger != nil {
		attrs := []attribute.KeyValue{
			attribute.String("tool", call.Function.Name),
			attribute.String("tool_call_id", call.ID),
			attribute.Int("exit_code", exitCode),
			attribute.Int64("duration_ms", elapsed.Milliseconds()),
			attribute.Int("output_bytes", outputLen),
			attribute.Bool("truncated", truncated),
		}
		if a.SessionID != "" {
			attrs = append(attrs, attribute.String("session_id", a.SessionID))
		}
		switch {
		case runErr != nil:
			a.Logger.ErrorContext(ctx, "tool call failed", append(attrs, attribute.String("error", runErr.Error()))...)
		case exitCode != 0:
			a.Logger.WarnContext(ctx, "tool call completed", attrs...)
		default:
			a.Logger.InfoContext(ctx, "tool call completed", attrs...)
		}
	}

	span.End()
}

// renderResult formats the captured output sent back to the model.
func renderResult(result tools.Result) string {
	var content strings.Builder
	_, _ = fmt.Fprintf(&content, "exit code: %d\n", result.ExitCode)
	if result.Stdout != "" {
		_, _ = content.WriteString("stdout:\n")
		_, _ = content.WriteString(result.Stdout)
		if !strings.HasSuffix(result.Stdout, "\n") {
			_ = content.WriteByte('\n')
		}
	}
	if result.Stderr != "" {
		_, _ = content.WriteString("stderr:\n")
		_, _ = content.WriteString(result.Stderr)
		if !strings.HasSuffix(result.Stderr, "\n") {
			_ = content.WriteByte('\n')
		}
	}
	if result.Truncated {
		_, _ = content.WriteString("[output truncated]\n")
	}
	return content.String()
}

// truncate cuts s to at most limit bytes without splitting a UTF-8 rune.
func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "..."
}
