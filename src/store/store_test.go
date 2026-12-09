package store_test

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/WywySenarios/wc-harness/src/store"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testConfig(t *testing.T) store.Config {
	t.Helper()
	host := os.Getenv("DATABASE_HOST")
	portRaw := os.Getenv("DATABASE_PORT")
	database := os.Getenv("DATABASE_NAME")
	user := os.Getenv("DATABASE_APP_USERNAME")
	password := os.Getenv("DATABASE_APP_PASSWORD")
	if host == "" || portRaw == "" || database == "" || user == "" || password == "" {
		t.Skip("DATABASE_HOST, DATABASE_PORT, DATABASE_NAME, DATABASE_APP_USERNAME and DATABASE_APP_PASSWORD are not set")
	}
	port, err := strconv.Atoi(portRaw)
	if err != nil || port < 1 || port > 65535 {
		t.Fatalf("DATABASE_PORT = %q, want 1..65535", portRaw)
	}
	return store.Config{
		Host:     host,
		Port:     uint16(port),
		Database: database,
		User:     user,
		Password: password,
	}
}

func testDB(t *testing.T) (*store.Store, *pgxpool.Pool, string, context.Context) {
	t.Helper()
	cfg := testConfig(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	poolConfig, err := pgxpool.ParseConfig("")
	if err != nil {
		st.Close()
		t.Fatalf("parse pool config: %v", err)
	}
	poolConfig.ConnConfig.Host = cfg.Host
	poolConfig.ConnConfig.Port = cfg.Port
	poolConfig.ConnConfig.Database = cfg.Database
	poolConfig.ConnConfig.User = cfg.User
	poolConfig.ConnConfig.Password = cfg.Password
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		st.Close()
		t.Fatalf("pool: %v", err)
	}

	id := fmt.Sprintf("ex-store-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanup, `DELETE FROM sessions WHERE id = $1`, id); err != nil {
			t.Errorf("cleanup %s: %v", id, err)
		}
		pool.Close()
		st.Close()
	})
	return st, pool, id, ctx
}

func TestStoreSessionLifecycle(t *testing.T) {
	st, pool, id, ctx := testDB(t)

	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status) VALUES ($1, 'pending')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	claimed, err := st.ClaimSession(ctx, id, "ex-model")
	if err != nil {
		t.Fatalf("ClaimSession: %v", err)
	}
	if !claimed {
		t.Fatal("ClaimSession = false, want true")
	}
	var status, model string
	if err := pool.QueryRow(ctx, `SELECT status, model FROM sessions WHERE id = $1`, id).Scan(&status, &model); err != nil {
		t.Fatalf("read session: %v", err)
	}
	if status != "active" {
		t.Errorf("status = %q, want active", status)
	}
	if model != "ex-model" {
		t.Errorf("model = %q, want ex-model", model)
	}

	for seq, text := range []string{"ex-he", "ex-llo"} {
		if _, err := st.AppendEvent(ctx, id, seq, store.Event{Type: "assistant_delta", Text: text}); err != nil {
			t.Fatalf("AppendEvent %d: %v", seq, err)
		}
	}

	rows, err := pool.Query(ctx, `SELECT seq FROM event_feed WHERE session_id = $1 ORDER BY seq`, id)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	var seqs []int
	for rows.Next() {
		var seq int
		if err := rows.Scan(&seq); err != nil {
			rows.Close()
			t.Fatalf("scan seq: %v", err)
		}
		seqs = append(seqs, seq)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(seqs) != 2 || seqs[0] != 0 || seqs[1] != 1 {
		t.Errorf("seqs = %v, want [0 1]", seqs)
	}

	if err := st.FinishTurn(ctx, id, "answer"); err != nil {
		t.Fatalf("FinishTurn: %v", err)
	}
	var turnStatus, reason string
	var inactive bool
	if err := pool.QueryRow(ctx,
		`SELECT status, inactivity_reason, inactive_since IS NOT NULL FROM sessions WHERE id = $1`, id,
	).Scan(&turnStatus, &reason, &inactive); err != nil {
		t.Fatalf("read turn state: %v", err)
	}
	if turnStatus != "idle" || reason != "answer" || !inactive {
		t.Errorf("turn state = %q/%q/%v, want idle/answer/true", turnStatus, reason, inactive)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM sessions WHERE id = $1`, id); err != nil {
		t.Fatalf("delete session: %v", err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM events WHERE session_id = $1`, id).Scan(&count); err != nil {
		t.Fatalf("count events: %v", err)
	}
	if count != 0 {
		t.Errorf("events after cascade = %d, want 0", count)
	}
}

func TestEmitterPersistsRecords(t *testing.T) {
	st, pool, id, ctx := testDB(t)

	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status) VALUES ($1, 'pending')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if claimed, err := st.ClaimSession(ctx, id, "ex-model"); err != nil {
		t.Fatalf("ClaimSession: %v", err)
	} else if !claimed {
		t.Fatal("ClaimSession = false, want true")
	}
	emitter := store.NewEmitter(context.WithoutCancel(ctx), st, id)
	emitter.SessionStart(id, "ex-model")
	emitter.AssistantDelta("ex-text")
	emitter.TurnEnd("answer")
	if err := emitter.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}

	rows, err := pool.Query(ctx,
		`SELECT seq, type, text, turn_end_reason FROM event_feed WHERE session_id = $1 ORDER BY seq`, id)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	defer rows.Close()

	type event struct {
		seq    int
		typ    string
		text   *string
		reason *string
	}
	var events []event
	for rows.Next() {
		var e event
		if err := rows.Scan(&e.seq, &e.typ, &e.text, &e.reason); err != nil {
			t.Fatalf("scan event: %v", err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %d, want 2", len(events))
	}
	if events[0].typ != "assistant_delta" || events[0].text == nil || *events[0].text != "ex-text" {
		t.Errorf("event 0 = %+v, want assistant_delta ex-text", events[0])
	}
	if events[1].typ != "turn_end" || events[1].reason == nil || *events[1].reason != "answer" {
		t.Errorf("event 1 = %+v, want turn_end answer", events[1])
	}
}
