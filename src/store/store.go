// Package store persists harness sessions and events in Postgres.
package store

import (
	"context"
	"errors"
	"fmt"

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

// ClaimSession atomically moves a pending session to running.
// It returns:
// * true when this caller claimed the session
// * false when the id exists but is not pending
// * an error when the id does not exist.
func (s *Store) ClaimSession(ctx context.Context, id string) (bool, error) {
	var claimed string
	err := s.pool.QueryRow(ctx,
		`UPDATE sessions SET status = 'running'
		 WHERE id = $1 AND status = 'pending'
		 RETURNING id`,
		id,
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

// AppendEvent inserts one event payload.
func (s *Store) AppendEvent(ctx context.Context, sessionID string, seq int, eventType string, payload []byte) error {
	_, err := s.pool.Exec(ctx,
		`INSERT INTO events (session_id, seq, type, payload) VALUES ($1, $2, $3, $4)`,
		sessionID, seq, eventType, string(payload),
	)
	if err != nil {
		return fmt.Errorf("append event: %w", err)
	}
	return nil
}

// FinishSession marks the session terminal.
func (s *Store) FinishSession(ctx context.Context, id, status string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE sessions SET status = $2, finished_at = now() WHERE id = $1`,
		id, status,
	)
	if err != nil {
		return fmt.Errorf("finish session: %w", err)
	}
	return nil
}
