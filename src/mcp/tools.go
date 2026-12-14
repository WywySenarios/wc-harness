package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/WywySenarios/wc-harness/src/tools"
	wclog "github.com/WywySenarios/wc-log/log"
)

const (
	// <server name>_<tool name>
	toolNameTemplate = "%s_%s"
	maxNameLength    = 64
	maxToolOutput    = 64 << 10
)

// Report is one server's discovery outcome.
type Report struct {
	Server    Server
	Connected bool
	ToolCount int
	Tools     []string
	Duration  time.Duration
	Err       error
}

// Reporter receives one Report per configured server, including failures.
type Reporter func(Report)

// Discover connects to every configured server and returns the tools they expose.
// Any connection or tool-listing failure aborts discovery and is returned to the caller.
// The closer releases every connection that was established.
func Discover(ctx context.Context, cfg *Config, existing *tools.Registry, logger *wclog.Logger, sessionID string, report Reporter) ([]tools.Tool, io.Closer, error) {
	if cfg == nil || len(cfg.Servers) == 0 {
		return nil, nopCloser{}, nil
	}

	var (
		discovered []tools.Tool
		sessions   []session
	)
	seen := make(map[string]struct{})
	for _, server := range cfg.Servers {
		serverTools, sess, err := discoverServer(ctx, server, existing, seen, logger, sessionID, report)
		if err != nil {
			_ = (&sessionCloser{sessions: sessions}).Close()
			return nil, nil, err
		}
		if sess != nil {
			sessions = append(sessions, sess)
		}
		discovered = append(discovered, serverTools...)
	}
	return discovered, &sessionCloser{sessions: sessions}, nil
}

// discoverServer connects to one server and builds its tools. Connection and
// listing failures are reported on the span and the log, then returned.
func discoverServer(ctx context.Context, server Server, existing *tools.Registry, seen map[string]struct{}, logger *wclog.Logger, sessionID string, report Reporter) ([]tools.Tool, session, error) {
	started := time.Now()
	spanCtx, span := startConnectSpan(ctx, logger, sessionID, server)
	defer span.End()

	var (
		toolCount  int
		toolNames  []string
		ok         bool
		connectErr error
	)
	defer func() {
		elapsed := time.Since(started)
		span.SetAttributes(
			attribute.Bool("ok", ok),
			attribute.Int("mcp.tool_count", toolCount),
			attribute.Int64("duration_ms", elapsed.Milliseconds()),
		)
		if connectErr != nil {
			span.RecordError(connectErr)
			span.SetStatus(codes.Error, connectErr.Error())
		}
		if logger != nil {
			attrs := []attribute.KeyValue{
				attribute.String("mcp_server", server.Name),
				attribute.String("mcp_url", server.URL),
				attribute.String("mcp_transport", server.Transport),
				attribute.Int("tool_count", toolCount),
				attribute.Bool("ok", ok),
				attribute.Int64("duration_ms", elapsed.Milliseconds()),
			}
			if connectErr != nil {
				attrs = append(attrs, attribute.String("error", connectErr.Error()))
				logger.WarnContext(spanCtx, "mcp connect failed", attrs...)
			} else {
				logger.InfoContext(spanCtx, "mcp connected", attrs...)
			}
		}
		if report != nil {
			report(Report{Server: server, Connected: ok, ToolCount: toolCount, Tools: toolNames, Duration: elapsed, Err: connectErr})
		}
	}()

	sess, err := newSession(spanCtx, server)
	if err != nil {
		connectErr = err
		return nil, nil, err
	}
	defs, err := sess.ListTools(spanCtx)
	if err != nil {
		connectErr = err
		_ = sess.Close()
		return nil, nil, err
	}

	serverTools := buildTools(spanCtx, server, sess, defs, existing, seen, logger)
	toolCount = len(serverTools)
	toolNames = make([]string, len(serverTools))
	for i, tool := range serverTools {
		toolNames[i] = tool.Name
	}
	ok = true
	return serverTools, sess, nil
}

// buildTools names and filters the discovered tools.
func buildTools(ctx context.Context, server Server, sess session, defs []toolDefinition, existing *tools.Registry, seen map[string]struct{}, logger *wclog.Logger) []tools.Tool {
	serverTools := make([]tools.Tool, 0, len(defs))
	for _, def := range defs {
		name, ok := toolName(server.Name, def.Name)
		if !ok {
			warnSkip(ctx, logger, server, def.Name, "name is empty or longer than 64 bytes")
			continue
		}
		if existing != nil {
			if _, found := existing.Lookup(name); found {
				warnSkip(ctx, logger, server, def.Name, "name collides with a staged tool")
				continue
			}
		}
		if _, found := seen[name]; found {
			warnSkip(ctx, logger, server, def.Name, "name collides with another MCP tool")
			continue
		}
		if len(def.InputSchema) == 0 || !json.Valid(def.InputSchema) {
			warnSkip(ctx, logger, server, def.Name, "inputSchema is missing or invalid")
			continue
		}

		seen[name] = struct{}{}
		mcpName := def.Name
		serverTools = append(serverTools, tools.Tool{
			Name:        name,
			Description: toolDescription(server, def),
			Parameters:  def.InputSchema,
			Exec: func(ctx context.Context, _ string, argsJSON string) (tools.Result, error) {
				return callTool(ctx, sess, mcpName, argsJSON)
			},
		})
	}
	return serverTools
}

func warnSkip(ctx context.Context, logger *wclog.Logger, server Server, tool, reason string) {
	if logger == nil {
		return
	}
	logger.WarnContext(ctx, "mcp tool skipped",
		attribute.String("mcp_server", server.Name),
		attribute.String("mcp_tool", tool),
		attribute.String("reason", reason),
	)
}

// toolName renders the model-facing name from the single template constant.
func toolName(server, tool string) (string, bool) {
	name := fmt.Sprintf(toolNameTemplate, sanitizeName(server), sanitizeName(tool))
	if len(name) > maxNameLength || strings.Trim(name, "_-") == "" {
		return "", false
	}
	return name, true
}

func sanitizeName(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func toolDescription(server Server, def toolDefinition) string {
	if def.Description != "" {
		return def.Description
	}
	return server.Name + ": " + def.Name
}

// callTool maps one MCP call onto the tools.Result contract.
func callTool(ctx context.Context, sess session, name, argsJSON string) (tools.Result, error) {
	started := time.Now()
	result, err := sess.CallTool(ctx, name, json.RawMessage(argsJSON))
	if err != nil {
		return tools.Result{StartedAt: started, Duration: time.Since(started)}, err
	}
	return mapResult(result, started), nil
}

func mapResult(result callToolResult, started time.Time) tools.Result {
	var text strings.Builder
	for _, block := range result.Content {
		switch block.Type {
		case "text":
			text.WriteString(block.Text)
			if !strings.HasSuffix(block.Text, "\n") {
				text.WriteByte('\n')
			}
		default:
			// Images, audio, and embedded resources are not sent to the model.
			_, _ = fmt.Fprintf(&text, "[%s content omitted]\n", block.Type)
		}
	}
	if text.Len() == 0 && len(result.StructuredContent) > 0 {
		text.Write(result.StructuredContent)
		text.WriteByte('\n')
	}

	out := tools.Result{StartedAt: started, Duration: time.Since(started)}
	if result.IsError {
		out.ExitCode = 1
		out.Stderr, out.Truncated = truncateOutput(text.String())
		return out
	}
	out.Stdout, out.Truncated = truncateOutput(text.String())
	return out
}

// truncateOutput caps one stream and reports whether it was cut.
func truncateOutput(value string) (string, bool) {
	if len(value) <= maxToolOutput {
		return value, false
	}
	cut := maxToolOutput
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut], true
}

// startConnectSpan opens the mcp.connect span, or returns the context's span
// when telemetry is disabled.
func startConnectSpan(ctx context.Context, logger *wclog.Logger, sessionID string, server Server) (context.Context, trace.Span) {
	if logger == nil {
		return ctx, trace.SpanFromContext(ctx)
	}
	attrs := []attribute.KeyValue{
		attribute.String("mcp.server", server.Name),
		attribute.String("mcp.url", server.URL),
		attribute.String("mcp.transport", server.Transport),
	}
	if sessionID != "" {
		attrs = append(attrs, attribute.String("session.id", sessionID))
	}
	return logger.Tracer("wc-harness").Start(ctx, "mcp.connect", trace.WithAttributes(attrs...))
}

type sessionCloser struct {
	sessions []session
}

func (c *sessionCloser) Close() error {
	var first error
	for _, sess := range c.sessions {
		if err := sess.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }
