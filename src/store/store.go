// Package store persists harness sessions and events in Postgres.
package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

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

// Open connects to Postgres and verifies the connection.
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

	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		return nil, fmt.Errorf("open postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	return &Store{pool: pool}, nil
}

// Close releases the pool.
func (s *Store) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// ClaimSession atomically marks a pending session as active.
// It returns:
// * true when this caller claimed the session
// * false when the id exists but is not pending
// * an error when the id does not exist.
func (s *Store) ClaimSession(ctx context.Context, id, model string) (bool, error) {
	var claimed string
	err := s.pool.QueryRow(ctx,
		`UPDATE sessions
		    SET status = 'active',
		        model = COALESCE(NULLIF($2, ''), model),
		        inactive_since = NULL,
		        inactivity_reason = NULL
		  WHERE id = $1 AND status = 'pending'
		 RETURNING id`,
		id, model,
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
	case "assistant_delta", "assistant_message":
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
			`INSERT INTO event_turn_end (event_id, event_type, reason) VALUES ($1, 'turn_end', $2)`,
			id, event.Reason)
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

// FinishTurn rolls the session row up from the turn_end reason.
func (s *Store) FinishTurn(ctx context.Context, id, reason string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE sessions
		    SET status = CASE WHEN $2 = 'answer' THEN 'idle' ELSE 'failure' END,
		        inactive_since = now(),
		        inactivity_reason = $2
		  WHERE id = $1`,
		id, reason,
	)
	if err != nil {
		return fmt.Errorf("finish turn: %w", err)
	}
	return nil
}
