// Package store persists harness sessions and events in Postgres.
package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrSubagentNesting reports an attempt to spawn a subagent from a subagent.
var ErrSubagentNesting = errors.New("subagents cannot invoke subagents")

// Config is one Postgres connection target.
type Config struct {
	Host     string
	Port     uint16
	Database string
	User     string
	Password string
}

// Store owns the Postgres connection pool.
type Store struct {
	pool *pgxpool.Pool
}

// Open connects to Postgres and verifies the connection. Transient failures are
// retried with exponential backoff until ctx is cancelled, so a worker does not
// crash-loop while the database starts.
func Open(ctx context.Context, cfg Config) (*Store, error) {
	if cfg.Host == "" || cfg.Port == 0 || cfg.Database == "" || cfg.User == "" || cfg.Password == "" {
		// @TODO remove: POC fail-closed; target is graceful degradation.
		return nil, errors.New("database connection fields are required")
	}
	poolConfig, err := pgxpool.ParseConfig("")
	if err != nil {
		return nil, fmt.Errorf("parse postgres config: %w", err)
	}
	poolConfig.ConnConfig.Host = cfg.Host
	poolConfig.ConnConfig.Port = cfg.Port
	poolConfig.ConnConfig.Database = cfg.Database
	poolConfig.ConnConfig.User = cfg.User
	poolConfig.ConnConfig.Password = cfg.Password

	delay := time.Second
	for {
		pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
		if err == nil {
			if err = pool.Ping(ctx); err == nil {
				return &Store{pool: pool}, nil
			}
			pool.Close()
		}
		if ctx.Err() != nil {
			return nil, fmt.Errorf("open postgres: %w", err)
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("open postgres: %w", err)
		case <-timer.C:
		}
		delay *= 2
		if delay > 30*time.Second {
			delay = 30 * time.Second
		}
	}
}

// Close releases the pool.
func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// ClaimSession atomically marks one named pending session as active.
// It returns:
// * true when this caller claimed the session
// * false when the id exists but is not pending
// * an error when the id does not exist.
func (s *Store) ClaimSession(ctx context.Context, id, workerID string) (bool, error) {
	var claimed string
	err := s.pool.QueryRow(ctx,
		`UPDATE sessions
		    SET status = 'active',
		        worker_id = $2,
		        lease_expires_at = now() + interval '90 seconds',
		        attempts = attempts + 1,
		        inactive_since = NULL,
		        inactivity_reason = NULL
		  WHERE id = $1 AND status = 'pending'
		 RETURNING id`,
		id, workerID,
	).Scan(&claimed)
	if err == nil {
		return true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("claim session: %w", err)
	}
	var exists bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM sessions WHERE id = $1)`,
		id,
	).Scan(&exists); err != nil {
		return false, fmt.Errorf("check session: %w", err)
	}
	if !exists {
		return false, fmt.Errorf("session %q not found", id)
	}
	return false, nil
}

// ClaimNext claims the oldest pending session, or reports that the queue is empty.
// FOR UPDATE SKIP LOCKED lets concurrent workers take distinct rows.
func (s *Store) ClaimNext(ctx context.Context, workerID string) (string, bool, error) {
	var id string
	err := s.pool.QueryRow(ctx,
		`UPDATE sessions
		    SET status = 'active',
		        worker_id = $1,
		        lease_expires_at = now() + interval '90 seconds',
		        attempts = attempts + 1,
		        inactive_since = NULL,
		        inactivity_reason = NULL
		  WHERE id = (
		        SELECT id FROM sessions
		         WHERE status = 'pending'
		         ORDER BY created_at
		         LIMIT 1
		         FOR UPDATE SKIP LOCKED)
		 RETURNING id`,
		workerID,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("claim next session: %w", err)
	}
	return id, true, nil
}

// SessionAgent returns the agent the session should use for its next turn.
func (s *Store) SessionAgent(ctx context.Context, id string) (string, error) {
	var name string
	if err := s.pool.QueryRow(ctx,
		`SELECT agent FROM sessions WHERE id = $1`,
		id,
	).Scan(&name); err != nil {
		return "", fmt.Errorf("session agent: %w", err)
	}
	return name, nil
}

// SessionProject returns the project name the session should use for its next turn.
func (s *Store) SessionProject(ctx context.Context, id string) (string, error) {
	var name string
	if err := s.pool.QueryRow(ctx,
		`SELECT project FROM sessions WHERE id = $1`,
		id,
	).Scan(&name); err != nil {
		return "", fmt.Errorf("session project: %w", err)
	}
	return name, nil
}

// SessionModel returns the model name the session should use for its next turn.
func (s *Store) SessionModel(ctx context.Context, id string) (string, error) {
	var name string
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(model, '') FROM sessions WHERE id = $1`,
		id,
	).Scan(&name); err != nil {
		return "", fmt.Errorf("session model: %w", err)
	}
	return name, nil
}

// SessionReasoningEffort returns the stored reasoning effort, or "" when unset.
func (s *Store) SessionReasoningEffort(ctx context.Context, id string) (string, error) {
	var effort string
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(reasoning_effort, '') FROM sessions WHERE id = $1`,
		id,
	).Scan(&effort); err != nil {
		return "", fmt.Errorf("session reasoning effort: %w", err)
	}
	return effort, nil
}

// SessionSource returns the invocation source ('manual' or 'subagent').
func (s *Store) SessionSource(ctx context.Context, id string) (string, error) {
	var source string
	if err := s.pool.QueryRow(ctx,
		`SELECT source FROM sessions WHERE id = $1`,
		id,
	).Scan(&source); err != nil {
		return "", fmt.Errorf("session source: %w", err)
	}
	return source, nil
}

// newSubagentID returns a session id matching sessions_id_check.
func newSubagentID() (string, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate subagent id: %w", err)
	}
	return "sub-" + hex.EncodeToString(raw[:]), nil
}

// CreateSubagent inserts a pending child session with its first user message.
// The child inherits the parent's project and model; the parent must be a manual session
// and parentCallEventID must be a tool_call event in the parent session.
func (s *Store) CreateSubagent(ctx context.Context, parentSessionID string, parentCallEventID int64, agent, prompt, project string) (string, error) {
	if agent == "" || prompt == "" || project == "" {
		return "", errors.New("subagent agent, prompt, and project are required")
	}
	id, err := newSubagentID()
	if err != nil {
		return "", err
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("create subagent: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var source string
	if err := tx.QueryRow(ctx,
		`SELECT source FROM sessions WHERE id = $1`,
		parentSessionID,
	).Scan(&source); err != nil {
		return "", fmt.Errorf("create subagent parent: %w", err)
	}
	if source != "manual" {
		return "", ErrSubagentNesting
	}

	var callInParent bool
	if err := tx.QueryRow(ctx,
		`SELECT EXISTS (
		     SELECT 1 FROM event_tool_call c
		       JOIN events e ON e.id = c.event_id
		      WHERE c.event_id = $1 AND e.session_id = $2)`,
		parentCallEventID, parentSessionID,
	).Scan(&callInParent); err != nil {
		return "", fmt.Errorf("create subagent call: %w", err)
	}
	if !callInParent {
		return "", fmt.Errorf("tool call event %d does not belong to session %q", parentCallEventID, parentSessionID)
	}

	if _, err := tx.Exec(ctx,
		`INSERT INTO sessions
		     (id, status, agent, project, source, parent_session_id,
		      parent_tool_call_id, model, reasoning_effort)
		 VALUES ($1, 'pending', $2, $3, 'subagent', $4, $5,
		         (SELECT model FROM sessions WHERE id = $4),
		         (SELECT reasoning_effort FROM sessions WHERE id = $4))`,
		id, agent, project, parentSessionID, parentCallEventID,
	); err != nil {
		return "", fmt.Errorf("create subagent session: %w", err)
	}

	var eventID int64
	if err := tx.QueryRow(ctx,
		`INSERT INTO events (session_id, seq, type) VALUES ($1, 0, 'user_message') RETURNING id`,
		id,
	).Scan(&eventID); err != nil {
		return "", fmt.Errorf("create subagent message: %w", err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO event_text (event_id, event_type, body) VALUES ($1, 'user_message', $2)`,
		eventID, prompt,
	); err != nil {
		return "", fmt.Errorf("create subagent message body: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("create subagent: %w", err)
	}
	return id, nil
}

// WaitSessionDone blocks until the session reaches 'idle' or 'failure' and returns that status.
// It LISTENs for the completion trigger and polls once a second as the correctness path.
func (s *Store) WaitSessionDone(ctx context.Context, id string) (string, error) {
	conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig.Copy())
	if err == nil {
		if _, err = conn.Exec(ctx, "LISTEN wc_session_done"); err != nil {
			closeConn(conn)
			conn = nil
		}
	} else {
		conn = nil
	}
	defer func() {
		if conn != nil {
			closeConn(conn)
		}
	}()

	poll := func() (string, bool, error) {
		var status string
		err := s.pool.QueryRow(ctx, `SELECT status FROM sessions WHERE id = $1`, id).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", false, fmt.Errorf("wait session %q: not found", id)
		}
		if err != nil {
			return "", false, fmt.Errorf("wait session: %w", err)
		}
		return status, status == "idle" || status == "failure", nil
	}

	for {
		status, done, err := poll()
		if err != nil {
			return "", err
		}
		if done {
			return status, nil
		}
		if conn == nil {
			timer := time.NewTimer(time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return "", ctx.Err()
			case <-timer.C:
			}
			continue
		}
		waitCtx, cancel := context.WithTimeout(ctx, time.Second)
		_, err = conn.WaitForNotification(waitCtx)
		timedOut := errors.Is(waitCtx.Err(), context.DeadlineExceeded)
		cancel()
		if err == nil || timedOut {
			continue
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		closeConn(conn)
		conn = nil
	}
}

func closeConn(conn *pgx.Conn) {
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = conn.Close(closeCtx)
}

// SubagentResult is the final state read from a finished subagent session.
type SubagentResult struct {
	Message string
	Reason  string
	Error   string
}

// SubagentResult reads the child's last assistant message, turn_end reason,
// and last error message.
func (s *Store) SubagentResult(ctx context.Context, id string) (SubagentResult, error) {
	var result SubagentResult
	if err := s.pool.QueryRow(ctx,
		`SELECT
		     COALESCE((SELECT text FROM event_feed
		                WHERE session_id = $1 AND type = 'assistant_message'
		                ORDER BY seq DESC LIMIT 1), ''),
		     COALESCE((SELECT turn_end_reason FROM event_feed
		                WHERE session_id = $1 AND type = 'turn_end'
		                ORDER BY seq DESC LIMIT 1), ''),
		     COALESCE((SELECT message FROM event_feed
		                WHERE session_id = $1 AND type = 'error'
		                ORDER BY seq DESC LIMIT 1), '')`,
		id,
	).Scan(&result.Message, &result.Reason, &result.Error); err != nil {
		return SubagentResult{}, fmt.Errorf("subagent result: %w", err)
	}
	return result, nil
}

// Heartbeat extends the lease.
// It returns false when this worker no longer owns the session, which means another worker has reclaimed it.
func (s *Store) Heartbeat(ctx context.Context, id, workerID string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE sessions
		    SET lease_expires_at = now() + interval '90 seconds'
		  WHERE id = $1 AND worker_id = $2 AND status = 'active'`,
		id, workerID,
	)
	if err != nil {
		return false, fmt.Errorf("heartbeat: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ReapExpired returns expired active sessions to the queue.
// A session that has already been claimed three times becomes a failure/interrupted row.
func (s *Store) ReapExpired(ctx context.Context) error {
	_, err := s.pool.Exec(ctx,
		`WITH expired AS (
		     SELECT id, attempts FROM sessions
		      WHERE status = 'active' AND lease_expires_at < now()
		      FOR UPDATE SKIP LOCKED)
		 UPDATE sessions s
		    SET status = CASE WHEN e.attempts >= 3 THEN 'failure' ELSE 'pending' END,
		        worker_id = NULL,
		        lease_expires_at = NULL,
		        inactive_since = CASE WHEN e.attempts >= 3 THEN now() ELSE NULL END,
		        inactivity_reason = CASE WHEN e.attempts >= 3 THEN 'interrupted' ELSE NULL END
		   FROM expired e
		  WHERE s.id = e.id`,
	)
	if err != nil {
		return fmt.Errorf("reap expired sessions: %w", err)
	}
	return nil
}

// ListenWake returns a capacity-one hint channel fed by LISTEN wc_wake. It
// reconnects with backoff; the caller's poll loop is the correctness path.
func (s *Store) ListenWake(ctx context.Context) <-chan struct{} {
	wake := make(chan struct{}, 1)
	go func() {
		defer close(wake)
		backoff := time.Second
		for ctx.Err() == nil {
			conn, err := pgx.ConnectConfig(ctx, s.pool.Config().ConnConfig.Copy())
			if err == nil {
				if _, err = conn.Exec(ctx, "LISTEN wc_wake"); err == nil {
					backoff = time.Second
					for {
						if _, err = conn.WaitForNotification(ctx); err != nil {
							break
						}
						select {
						case wake <- struct{}{}:
						default:
						}
					}
				}
				closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
				_ = conn.Close(closeCtx)
				closeCancel()
			}
			if ctx.Err() != nil {
				return
			}
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff *= 2
			if backoff > 30*time.Second {
				backoff = 30 * time.Second
			}
		}
	}()
	return wake
}

// Event is one typed event to append. Only the fields for Type are used.
type Event struct {
	Type string

	Text string

	CallID    string
	Name      string
	Arguments string

	CallEventID int64
	StartedAt   time.Time
	ExitCode    int
	DurationMS  int64
	Output      string
	Truncated   bool

	Message string
	Reason  string
	Agent   string

	Model            string
	PromptTokens     int
	CompletionTokens int
	CachedTokens     *int
	ReasoningTokens  *int
}

// AppendEvent atomically inserts the base event row and its typed child.
// It returns the new events.id.
func (s *Store) AppendEvent(ctx context.Context, sessionID string, seq int, event Event) (int64, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("append event: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var id int64
	if err := tx.QueryRow(ctx,
		`INSERT INTO events (session_id, seq, type) VALUES ($1, $2, $3) RETURNING id`,
		sessionID, seq, event.Type,
	).Scan(&id); err != nil {
		return 0, fmt.Errorf("append event: %w", err)
	}

	switch event.Type {
	case "user_message", "assistant_delta", "assistant_message":
		_, err = tx.Exec(ctx,
			`INSERT INTO event_text (event_id, event_type, body) VALUES ($1, $2, $3)`,
			id, event.Type, event.Text)
	case "tool_call":
		_, err = tx.Exec(ctx,
			`INSERT INTO event_tool_call (event_id, event_type, call_id, name, arguments)
			 VALUES ($1, 'tool_call', $2, $3, $4)`,
			id, event.CallID, event.Name, event.Arguments)
	case "tool_result":
		_, err = tx.Exec(ctx,
			`INSERT INTO event_tool_result
			     (event_id, event_type, call_event_id, started_at, exit_code, duration_ms, output, truncated)
			 VALUES ($1, 'tool_result', $2, $3, $4, $5, $6, $7)`,
			id, event.CallEventID, event.StartedAt, event.ExitCode, event.DurationMS, event.Output, event.Truncated)
	case "error":
		_, err = tx.Exec(ctx,
			`INSERT INTO event_error (event_id, event_type, message) VALUES ($1, 'error', $2)`,
			id, event.Message)
	case "turn_end":
		_, err = tx.Exec(ctx,
			`INSERT INTO event_turn_end (event_id, event_type, reason, agent)
			 VALUES ($1, 'turn_end', $2, NULLIF($3, ''))`,
			id, event.Reason, event.Agent)
	case "usage":
		_, err = tx.Exec(ctx,
			`INSERT INTO event_usage
			     (event_id, event_type, model, prompt_tokens, completion_tokens, cached_tokens, reasoning_tokens)
			 VALUES ($1, 'usage', NULLIF($2, ''), $3, $4, $5, $6)`,
			id, event.Model, event.PromptTokens, event.CompletionTokens, event.CachedTokens, event.ReasoningTokens)
	}
	if err != nil {
		return 0, fmt.Errorf("append event %s: %w", event.Type, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("append event: %w", err)
	}
	return id, nil
}

// RecordToolInput populates tool_input and tool_input_bash from the call arguments.
func (s *Store) RecordToolInput(ctx context.Context, callEventID int64, tool, argsJSON string) error {
	_, err := s.pool.Exec(ctx,
		`SELECT wc_tools.record_input($1, $2, $3::jsonb)`,
		callEventID, tool, argsJSON,
	)
	if err != nil {
		return fmt.Errorf("record tool input: %w", err)
	}
	return nil
}

// MCPStatus is one server's discovery outcome for one session.
type MCPStatus struct {
	Server     string
	URL        string
	Transport  string
	Connected  bool
	ToolCount  int
	Tools      []string
	DurationMS int64
	Err        error
}

// RecordMCP upserts the latest discovery outcome for one server in a session.
func (s *Store) RecordMCP(ctx context.Context, sessionID string, status MCPStatus) error {
	state := "connected"
	message := ""
	if !status.Connected {
		state = "failed"
		if status.Err != nil {
			message = status.Err.Error()
		}
	}
	tools := status.Tools
	if tools == nil {
		tools = []string{}
	}
	encoded, err := json.Marshal(tools)
	if err != nil {
		return fmt.Errorf("encode mcp tools: %w", err)
	}
	_, err = s.pool.Exec(ctx,
		`INSERT INTO session_mcp
		     (session_id, server, url, transport, status, tool_count, tools, error, duration_ms, updated_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, now())
		 ON CONFLICT (session_id, server) DO UPDATE SET
		     url = EXCLUDED.url,
		     transport = EXCLUDED.transport,
		     status = EXCLUDED.status,
		     tool_count = EXCLUDED.tool_count,
		     tools = EXCLUDED.tools,
		     error = EXCLUDED.error,
		     duration_ms = EXCLUDED.duration_ms,
		     updated_at = now()`,
		sessionID, status.Server, status.URL, status.Transport, state, status.ToolCount, encoded, message, status.DurationMS,
	)
	if err != nil {
		return fmt.Errorf("record mcp status: %w", err)
	}
	return nil
}

// FinishTurn rolls the session row up from the turn_end reason.
// The worker_id must match because our current pod may be considered a zombie by the database.
func (s *Store) FinishTurn(ctx context.Context, id, workerID, reason string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE sessions
		    SET status = CASE WHEN $3 = 'answer' THEN 'idle' ELSE 'failure' END,
		        inactive_since = now(),
		        inactivity_reason = $3,
		        worker_id = NULL,
		        lease_expires_at = NULL
		  WHERE id = $1 AND worker_id = $2`,
		id, workerID, reason,
	)
	if err != nil {
		return fmt.Errorf("finish turn: %w", err)
	}
	return nil
}

// Message is one turn replayed into a new model request.
type Message struct {
	Role    string
	Content string
}

// LoadConversation rebuilds the chat history for a session from the event feed.
// Each user message pairs with the last assistant message from that turn; tool
// traffic and streamed deltas are not replayed.
func (s *Store) LoadConversation(ctx context.Context, id string) ([]Message, error) {
	rows, err := s.pool.Query(ctx,
		`SELECT type, text
		   FROM event_feed
		  WHERE session_id = $1 AND type IN ('user_message', 'assistant_message')
		  ORDER BY seq`,
		id,
	)
	if err != nil {
		return nil, fmt.Errorf("load conversation: %w", err)
	}
	defer rows.Close()

	var conversation []Message
	lastAssistant := -1
	for rows.Next() {
		var typ string
		var text *string
		if err := rows.Scan(&typ, &text); err != nil {
			return nil, fmt.Errorf("scan conversation: %w", err)
		}
		body := ""
		if text != nil {
			body = *text
		}
		switch typ {
		case "user_message":
			conversation = append(conversation, Message{Role: "user", Content: body})
			lastAssistant = -1
		case "assistant_message":
			if lastAssistant >= 0 {
				conversation[lastAssistant].Content = body
			} else {
				conversation = append(conversation, Message{Role: "assistant", Content: body})
				lastAssistant = len(conversation) - 1
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("load conversation: %w", err)
	}
	return conversation, nil
}

// StartingSeq returns the next unused sequence number for a session.
func (s *Store) StartingSeq(ctx context.Context, id string) (int, error) {
	var seq int
	if err := s.pool.QueryRow(ctx,
		`SELECT COALESCE(MAX(seq), -1) + 1 FROM events WHERE session_id = $1`,
		id,
	).Scan(&seq); err != nil {
		return 0, fmt.Errorf("starting seq: %w", err)
	}
	return seq, nil
}
