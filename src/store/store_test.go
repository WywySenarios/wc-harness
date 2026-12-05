package store_test

import (
	"context"
	"encoding/json"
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

// @TODO claim tests: pending -> running true, second claim false, completed/failed false, missing id error.
func TestStoreSessionLifecycle(t *testing.T) {
	st, pool, id, ctx := testDB(t)

	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status) VALUES ($1, 'pending')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	claimed, err := st.ClaimSession(ctx, id)
	if err != nil {
		t.Fatalf("ClaimSession: %v", err)
	}
	if !claimed {
		t.Fatal("ClaimSession = false, want true")
	}
	var status string
	if err := pool.QueryRow(ctx, `SELECT status FROM sessions WHERE id = $1`, id).Scan(&status); err != nil {
		t.Fatalf("read status: %v", err)
	}
	if status != "running" {
		t.Errorf("status = %q, want running", status)
	}

	for seq, text := range []string{"ex-he", "ex-llo"} {
		payload, err := json.Marshal(map[string]any{"type": "assistant_delta", "text": text})
		if err != nil {
			t.Fatalf("marshal event %d: %v", seq, err)
		}
		if err := st.AppendEvent(ctx, id, seq, "assistant_delta", payload); err != nil {
			t.Fatalf("AppendEvent %d: %v", seq, err)
		}
	}

	rows, err := pool.Query(ctx, `SELECT seq FROM events WHERE session_id = $1 ORDER BY seq`, id)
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

	if err := st.FinishSession(ctx, id, "completed"); err != nil {
		t.Fatalf("FinishSession: %v", err)
	}
	var finished *time.Time
	if err := pool.QueryRow(ctx, `SELECT finished_at FROM sessions WHERE id = $1`, id).Scan(&finished); err != nil {
		t.Fatalf("read finished_at: %v", err)
	}
	if finished == nil {
		t.Error("finished_at is NULL")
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
	if claimed, err := st.ClaimSession(ctx, id); err != nil {
		t.Fatalf("ClaimSession: %v", err)
	} else if !claimed {
		t.Fatal("ClaimSession = false, want true")
	}
	emitter := store.NewEmitter(context.WithoutCancel(ctx), st, id)
	emitter.SessionStart(id, "ex-model")
	emitter.AssistantDelta("ex-text")
	emitter.SessionEnd(true)
	if err := emitter.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}

	rows, err := pool.Query(ctx, `SELECT seq, type, payload FROM events WHERE session_id = $1 ORDER BY seq`, id)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	defer rows.Close()

	type event struct {
		seq     int
		typ     string
		payload []byte
	}
	var events []event
	for rows.Next() {
		var e event
		if err := rows.Scan(&e.seq, &e.typ, &e.payload); err != nil {
			t.Fatalf("scan event: %v", err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("events = %d, want 3", len(events))
	}
	if events[1].typ != "assistant_delta" {
		t.Errorf("type = %q, want assistant_delta", events[1].typ)
	}

	var record map[string]any
	if err := json.Unmarshal(events[1].payload, &record); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if record["type"] != "assistant_delta" || record["text"] != "ex-text" {
		t.Errorf("payload = %v, want assistant_delta ex-text", record)
	}
}
