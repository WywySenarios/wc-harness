package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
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

// testDB returns a store, a raw pool, and a unique id prefix. Every row the
// test creates must start with the prefix so cleanup stays local.
func testDB(t *testing.T) (*store.Store, *pgxpool.Pool, string, context.Context) {
	t.Helper()
	cfg := testConfig(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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

	prefix := fmt.Sprintf("ex-store-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanup, `DELETE FROM sessions WHERE id LIKE $1`, prefix+"%"); err != nil {
			t.Errorf("cleanup %s*: %v", prefix, err)
		}
		pool.Close()
		st.Close()
	})
	return st, pool, prefix, ctx
}

func TestStoreSessionLifecycle(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	id := prefix + "-life"

	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project, model, reasoning_effort) VALUES ($1, 'pending', 'fuse-test-project', 'ex-model', 'none')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	claimed, err := st.ClaimSession(ctx, id, "worker-a")
	if err != nil {
		t.Fatalf("ClaimSession: %v", err)
	}
	if !claimed {
		t.Fatal("ClaimSession = false, want true")
	}
	var status, model, worker string
	var leaseSet bool
	if err := pool.QueryRow(ctx,
		`SELECT status, model, worker_id, lease_expires_at IS NOT NULL FROM sessions WHERE id = $1`, id,
	).Scan(&status, &model, &worker, &leaseSet); err != nil {
		t.Fatalf("read session: %v", err)
	}
	if status != "active" {
		t.Errorf("status = %q, want active", status)
	}
	if model != "ex-model" {
		t.Errorf("model = %q, want ex-model", model)
	}
	if got, err := st.SessionModel(ctx, id); err != nil || got != "ex-model" {
		t.Errorf("SessionModel = %q/%v, want ex-model/nil", got, err)
	}
	if got, err := st.SessionReasoningEffort(ctx, id); err != nil || got != "none" {
		t.Errorf("SessionReasoningEffort = %q/%v, want none/nil", got, err)
	}
	if worker != "worker-a" || !leaseSet {
		t.Errorf("worker/lease = %q/%v, want worker-a/true", worker, leaseSet)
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

	if err := st.FinishTurn(ctx, id, "worker-a", "answer"); err != nil {
		t.Fatalf("FinishTurn: %v", err)
	}
	var turnStatus, reason string
	var inactive, leaseCleared bool
	if err := pool.QueryRow(ctx,
		`SELECT status, inactivity_reason, inactive_since IS NOT NULL,
		        worker_id IS NULL AND lease_expires_at IS NULL
		   FROM sessions WHERE id = $1`, id,
	).Scan(&turnStatus, &reason, &inactive, &leaseCleared); err != nil {
		t.Fatalf("read turn state: %v", err)
	}
	if turnStatus != "idle" || reason != "answer" || !inactive || !leaseCleared {
		t.Errorf("turn state = %q/%q/%v/%v, want idle/answer/true/true", turnStatus, reason, inactive, leaseCleared)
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
	st, pool, prefix, ctx := testDB(t)
	id := prefix + "-emit"

	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if claimed, err := st.ClaimSession(ctx, id, "worker-a"); err != nil {
		t.Fatalf("ClaimSession: %v", err)
	} else if !claimed {
		t.Fatal("ClaimSession = false, want true")
	}
	emitter := store.NewEmitter(context.WithoutCancel(ctx), st, id)
	emitter.SessionStart(id, "ex-model")
	emitter.SetAgent("reviewer")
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

	var agent *string
	if err := pool.QueryRow(ctx,
		`SELECT te.agent FROM event_turn_end te
		   JOIN events e ON e.id = te.event_id
		  WHERE e.session_id = $1`, id,
	).Scan(&agent); err != nil {
		t.Fatalf("read turn-end agent: %v", err)
	}
	if agent == nil || *agent != "reviewer" {
		t.Errorf("turn-end agent = %v, want reviewer", agent)
	}
}

func TestEmitterPersistsUsage(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	id := prefix + "-usage"

	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	emitter := store.NewEmitter(context.WithoutCancel(ctx), st, id)
	cached := 2
	emitter.Usage("ex-model", 12, 5, &cached, nil)
	if err := emitter.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}

	var (
		model            *string
		prompt, complete int
		gotCached        *int
		reasoning        *int
	)
	if err := pool.QueryRow(ctx,
		`SELECT usage_model, prompt_tokens, completion_tokens, cached_tokens, reasoning_tokens
		   FROM event_feed WHERE session_id = $1 AND type = 'usage'`, id,
	).Scan(&model, &prompt, &complete, &gotCached, &reasoning); err != nil {
		t.Fatalf("read usage event: %v", err)
	}
	if model == nil || *model != "ex-model" {
		t.Errorf("model = %v, want ex-model", model)
	}
	if prompt != 12 || complete != 5 {
		t.Errorf("tokens = %d/%d, want 12/5", prompt, complete)
	}
	if gotCached == nil || *gotCached != 2 {
		t.Errorf("cached_tokens = %v, want 2", gotCached)
	}
	if reasoning != nil {
		t.Errorf("reasoning_tokens = %d, want NULL", *reasoning)
	}
}

func TestClaimNextOrdersAndSkipsLocked(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	first := prefix + "-first"
	second := prefix + "-second"

	if _, err := pool.Exec(ctx,
		`INSERT INTO sessions (id, status, created_at, project) VALUES
		     ($1, 'pending', '1970-01-01T00:00:00Z', 'fuse-test-project'),
		     ($2, 'pending', '1970-01-02T00:00:00Z', 'fuse-test-project')`,
		first, second,
	); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM sessions WHERE id = $1 FOR UPDATE`, first); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("lock first: %v", err)
	}

	id, ok, err := st.ClaimNext(ctx, "worker-a")
	if err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("ClaimNext: %v", err)
	}
	if !ok || id != second {
		_ = tx.Rollback(ctx)
		t.Fatalf("ClaimNext = %q/%v, want %q/true (locked row skipped)", id, ok, second)
	}

	if err := tx.Commit(ctx); err != nil {
		t.Fatalf("commit: %v", err)
	}

	id, ok, err = st.ClaimNext(ctx, "worker-a")
	if err != nil {
		t.Fatalf("ClaimNext: %v", err)
	}
	if !ok || id != first {
		t.Fatalf("ClaimNext = %q/%v, want %q/true", id, ok, first)
	}

	if _, ok, err := st.ClaimNext(ctx, "worker-a"); err != nil {
		t.Fatalf("ClaimNext: %v", err)
	} else if ok {
		t.Fatal("ClaimNext found a row, want empty queue")
	}
}

func TestHeartbeatDetectsLostLease(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	id := prefix + "-heart"

	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if claimed, err := st.ClaimSession(ctx, id, "worker-a"); err != nil || !claimed {
		t.Fatalf("ClaimSession = %v/%v, want true", claimed, err)
	}

	ok, err := st.Heartbeat(ctx, id, "worker-a")
	if err != nil || !ok {
		t.Fatalf("Heartbeat = %v/%v, want true", ok, err)
	}

	if _, err := pool.Exec(ctx, `UPDATE sessions SET worker_id = 'worker-b' WHERE id = $1`, id); err != nil {
		t.Fatalf("steal lease: %v", err)
	}
	if ok, err := st.Heartbeat(ctx, id, "worker-a"); err != nil || ok {
		t.Fatalf("Heartbeat after loss = %v/%v, want false", ok, err)
	}
}

func TestReapExpiredRequeuesThenFails(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	id := prefix + "-reap"

	if _, err := pool.Exec(ctx,
		`INSERT INTO sessions (id, status, created_at, project) VALUES ($1, 'pending', '1970-01-01T00:00:00Z', 'fuse-test-project')`, id,
	); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	for attempt := 1; attempt <= 3; attempt++ {
		got, claimed, err := st.ClaimNext(ctx, "worker-a")
		if err != nil {
			t.Fatalf("attempt %d ClaimNext: %v", attempt, err)
		}
		if !claimed || got != id {
			t.Fatalf("attempt %d ClaimNext = %q/%v, want %q/true", attempt, got, claimed, id)
		}
		if _, err := pool.Exec(ctx,
			`UPDATE sessions SET lease_expires_at = now() - interval '1 second' WHERE id = $1`, id,
		); err != nil {
			t.Fatalf("expire lease: %v", err)
		}
		if err := st.ReapExpired(ctx); err != nil {
			t.Fatalf("attempt %d ReapExpired: %v", attempt, err)
		}

		var status string
		var attempts int
		if err := pool.QueryRow(ctx,
			`SELECT status, attempts FROM sessions WHERE id = $1`, id,
		).Scan(&status, &attempts); err != nil {
			t.Fatalf("read session: %v", err)
		}
		if attempts != attempt {
			t.Fatalf("attempts = %d, want %d", attempts, attempt)
		}
		want := "pending"
		if attempt == 3 {
			want = "failure"
		}
		if status != want {
			t.Fatalf("attempt %d status = %q, want %q", attempt, status, want)
		}
	}

	var reason string
	var cleared bool
	if err := pool.QueryRow(ctx,
		`SELECT inactivity_reason, worker_id IS NULL AND lease_expires_at IS NULL
		   FROM sessions WHERE id = $1`, id,
	).Scan(&reason, &cleared); err != nil {
		t.Fatalf("read final state: %v", err)
	}
	if reason != "interrupted" || !cleared {
		t.Errorf("final state = %q/%v, want interrupted/true", reason, cleared)
	}
}

func TestListenWakeNotifiesAndCoalesces(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	wakeCtx, stopListening := context.WithCancel(ctx)
	defer stopListening()

	wake := st.ListenWake(wakeCtx)
	// ListenWake connects asynchronously; give the LISTEN time to register.
	time.Sleep(300 * time.Millisecond)

	id := prefix + "-wake"
	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	select {
	case <-wake:
	case <-time.After(5 * time.Second):
		t.Fatal("no wake after inserting a pending session")
	}

	// The channel holds at most one hint; duplicates are dropped.
	for range 3 {
		if _, err := pool.Exec(ctx, `NOTIFY wc_wake`); err != nil {
			t.Fatalf("notify: %v", err)
		}
	}
	select {
	case <-wake:
	case <-time.After(5 * time.Second):
		t.Fatal("no wake after NOTIFY")
	}
	select {
	case <-wake:
		t.Fatal("received a second coalesced wake, want at most one")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestEmitterSeedsSeqAfterPriorEvents(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	id := prefix + "-seq"

	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if claimed, err := st.ClaimSession(ctx, id, "worker-a"); err != nil || !claimed {
		t.Fatalf("ClaimSession = %v/%v, want true", claimed, err)
	}
	if _, err := st.AppendEvent(ctx, id, 0, store.Event{Type: "user_message", Text: "ex-question"}); err != nil {
		t.Fatalf("append user message: %v", err)
	}

	emitter := store.NewEmitter(context.WithoutCancel(ctx), st, id)
	emitter.AssistantDelta("ex-text")
	if err := emitter.Err(); err != nil {
		t.Fatalf("Err: %v", err)
	}

	rows, err := pool.Query(ctx, `SELECT seq, type FROM events WHERE session_id = $1 ORDER BY seq`, id)
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var seq int
		var typ string
		if err := rows.Scan(&seq, &typ); err != nil {
			t.Fatalf("scan event: %v", err)
		}
		got = append(got, fmt.Sprintf("%d:%s", seq, typ))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	want := []string{"0:user_message", "1:assistant_delta"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

func TestSessionAgentDefaultAndConstraint(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	id := prefix + "-agent"

	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	got, err := st.SessionAgent(ctx, id)
	if err != nil {
		t.Fatalf("SessionAgent default: %v", err)
	}
	if got != "scribe" {
		t.Errorf("default agent = %q, want scribe", got)
	}

	if _, err := pool.Exec(ctx, `UPDATE sessions SET agent = 'reviewer' WHERE id = $1`, id); err != nil {
		t.Fatalf("set agent: %v", err)
	}
	if got, err = st.SessionAgent(ctx, id); err != nil {
		t.Fatalf("SessionAgent: %v", err)
	}
	if got != "reviewer" {
		t.Errorf("agent = %q, want reviewer", got)
	}

	if _, err := pool.Exec(ctx, `UPDATE sessions SET agent = 'Bad Name' WHERE id = $1`, id); err == nil {
		t.Error("invalid agent update = nil, want a check constraint error")
	}

	var nullable string
	if err := pool.QueryRow(ctx,
		`SELECT is_nullable FROM information_schema.columns
		  WHERE table_schema = current_schema()
		    AND table_name = 'sessions' AND column_name = 'agent'`,
	).Scan(&nullable); err != nil {
		t.Fatalf("read column metadata: %v", err)
	}
	if nullable != "NO" {
		t.Errorf("agent is_nullable = %q, want NO", nullable)
	}
}

func TestSessionProjectReadsAndUpdates(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	id := prefix + "-project"

	if _, err := pool.Exec(ctx,
		`INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id,
	); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	got, err := st.SessionProject(ctx, id)
	if err != nil {
		t.Fatalf("SessionProject: %v", err)
	}
	if got != "fuse-test-project" {
		t.Errorf("project = %q, want fuse-test-project", got)
	}

	if _, err := pool.Exec(ctx, `UPDATE sessions SET project = 'wc' WHERE id = $1`, id); err != nil {
		t.Fatalf("set project: %v", err)
	}
	if got, err = st.SessionProject(ctx, id); err != nil {
		t.Fatalf("SessionProject after update: %v", err)
	}
	if got != "wc" {
		t.Errorf("project = %q, want wc", got)
	}
}

func TestSessionProjectRejectsInvalidName(t *testing.T) {
	_, pool, prefix, ctx := testDB(t)
	id := prefix + "-project"

	if _, err := pool.Exec(ctx,
		`INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id,
	); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET project = 'Bad Name' WHERE id = $1`, id); err == nil {
		t.Error("invalid project update = nil, want a check constraint error")
	}
}

func TestSessionProjectHasNoDefault(t *testing.T) {
	_, pool, prefix, ctx := testDB(t)

	if _, err := pool.Exec(ctx,
		`INSERT INTO sessions (id, status) VALUES ($1, 'pending')`, prefix+"-project-default",
	); err == nil {
		t.Error("insert without project = nil, want a not-null error (there is no default)")
	}

	var defaultIsNull bool
	var nullable string
	if err := pool.QueryRow(ctx,
		`SELECT column_default IS NULL, is_nullable FROM information_schema.columns
		  WHERE table_schema = current_schema()
		    AND table_name = 'sessions' AND column_name = 'project'`,
	).Scan(&defaultIsNull, &nullable); err != nil {
		t.Fatalf("read column metadata: %v", err)
	}
	if !defaultIsNull {
		t.Error("project column has a default, want NULL")
	}
	if nullable != "NO" {
		t.Errorf("project is_nullable = %q, want NO", nullable)
	}
}

func TestLoadConversationCollapsesTurns(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	id := prefix + "-conv"

	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if claimed, err := st.ClaimSession(ctx, id, "worker-a"); err != nil || !claimed {
		t.Fatalf("ClaimSession = %v/%v, want true", claimed, err)
	}

	events := []store.Event{
		{Type: "user_message", Text: "ex-q1"},
		{Type: "assistant_delta", Text: "ex-stream"},
		{Type: "assistant_message", Text: "ex-a1"},
		{Type: "user_message", Text: "ex-q2"},
	}
	for seq, event := range events {
		if _, err := st.AppendEvent(ctx, id, seq, event); err != nil {
			t.Fatalf("append event %d: %v", seq, err)
		}
	}

	got, err := st.LoadConversation(ctx, id)
	if err != nil {
		t.Fatalf("LoadConversation: %v", err)
	}
	want := []store.Message{
		{Role: "user", Content: "ex-q1"},
		{Role: "assistant", Content: "ex-a1"},
		{Role: "user", Content: "ex-q2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("conversation = %+v, want %+v", got, want)
	}
}

func TestRecordMCP(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	id := prefix + "-mcp"
	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	if err := st.RecordMCP(ctx, id, store.MCPStatus{
		Server: "docs", URL: "http://docs:2530/sse", Transport: "sse",
		Connected: true, ToolCount: 2, Tools: []string{"docs_search", "docs_get"}, DurationMS: 12,
	}); err != nil {
		t.Fatalf("RecordMCP connected: %v", err)
	}

	var (
		status    string
		toolCount int
		toolsJSON []byte
	)
	if err := pool.QueryRow(ctx,
		`SELECT status, tool_count, tools FROM session_mcp WHERE session_id = $1 AND server = 'docs'`, id,
	).Scan(&status, &toolCount, &toolsJSON); err != nil {
		t.Fatalf("read mcp: %v", err)
	}
	if status != "connected" || toolCount != 2 {
		t.Fatalf("mcp = %s/%d, want connected/2", status, toolCount)
	}
	var tools []string
	if err := json.Unmarshal(toolsJSON, &tools); err != nil {
		t.Fatalf("decode tools: %v", err)
	}
	if len(tools) != 2 || tools[0] != "docs_search" || tools[1] != "docs_get" {
		t.Fatalf("tools = %v", tools)
	}

	if err := st.RecordMCP(ctx, id, store.MCPStatus{
		Server: "docs", URL: "http://docs:2530/sse", Transport: "sse",
		Connected: false, Err: fmt.Errorf("connection refused"),
	}); err != nil {
		t.Fatalf("RecordMCP failed: %v", err)
	}
	var message string
	if err := pool.QueryRow(ctx,
		`SELECT status, error FROM session_mcp WHERE session_id = $1 AND server = 'docs'`, id,
	).Scan(&status, &message); err != nil {
		t.Fatalf("read mcp after update: %v", err)
	}
	if status != "failed" || message != "connection refused" {
		t.Fatalf("mcp = %s/%q, want failed/connection refused", status, message)
	}

	if _, err := pool.Exec(ctx, `DELETE FROM sessions WHERE id = $1`, id); err != nil {
		t.Fatalf("delete session: %v", err)
	}
}

func seedParentCall(t *testing.T, pool *pgxpool.Pool, ctx context.Context, parentID string) int64 {
	t.Helper()
	if _, err := pool.Exec(ctx,
		`INSERT INTO sessions (id, status, project, model, reasoning_effort) VALUES ($1, 'pending', 'fuse-test-project', 'ex-parent-model', 'none')`, parentID,
	); err != nil {
		t.Fatalf("seed parent session: %v", err)
	}
	var eventID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO events (session_id, seq, type) VALUES ($1, 0, 'tool_call') RETURNING id`, parentID,
	).Scan(&eventID); err != nil {
		t.Fatalf("seed tool call event: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO event_tool_call (event_id, event_type, call_id, name, arguments)
		 VALUES ($1, 'tool_call', 'ex_call', 'task', '{}')`, eventID,
	); err != nil {
		t.Fatalf("seed tool call: %v", err)
	}
	return eventID
}

func TestCreateSubagentAndWaitSessionDone(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	parent := prefix + "-parent"
	callEventID := seedParentCall(t, pool, ctx, parent)

	child, err := st.CreateSubagent(ctx, parent, callEventID, "reviewer", "ex-subagent prompt", "fuse-test-project")
	if err != nil {
		t.Fatalf("CreateSubagent: %v", err)
	}
	var (
		source, status, agent, project, parentID, body, model, effort string
		parentCall                                                    int64
	)
	if err := pool.QueryRow(ctx,
		`SELECT source, status, agent, project, parent_session_id, parent_tool_call_id, model, reasoning_effort
		   FROM sessions WHERE id = $1`, child,
	).Scan(&source, &status, &agent, &project, &parentID, &parentCall, &model, &effort); err != nil {
		t.Fatalf("read child: %v", err)
	}
	if source != "subagent" || status != "pending" || agent != "reviewer" || project != "fuse-test-project" || parentID != parent || parentCall != callEventID || model != "ex-parent-model" || effort != "none" {
		t.Fatalf("child = %q/%q/%q/%q/%q/%d/%q/%q, want subagent/pending/reviewer/fuse-test-project/%s/%d/ex-parent-model/none",
			source, status, agent, project, parentID, parentCall, model, effort, parent, callEventID)
	}
	if err := pool.QueryRow(ctx,
		`SELECT text FROM event_feed WHERE session_id = $1 AND seq = 0 AND type = 'user_message'`, child,
	).Scan(&body); err != nil {
		t.Fatalf("read child message: %v", err)
	}
	if body != "ex-subagent prompt" {
		t.Fatalf("child prompt = %q, want ex-subagent prompt", body)
	}

	waitCtx, cancelWait := context.WithTimeout(ctx, 10*time.Second)
	defer cancelWait()
	statusCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		got, err := st.WaitSessionDone(waitCtx, child)
		if err != nil {
			errCh <- err
			return
		}
		statusCh <- got
	}()
	// Give LISTEN time to register before the completion trigger fires.
	time.Sleep(300 * time.Millisecond)

	if claimed, err := st.ClaimSession(ctx, child, "worker-b"); err != nil || !claimed {
		t.Fatalf("ClaimSession(child) = %v/%v, want true", claimed, err)
	}
	if _, err := st.AppendEvent(ctx, child, 1, store.Event{Type: "assistant_message", Text: "ex-answer"}); err != nil {
		t.Fatalf("append answer: %v", err)
	}
	if _, err := st.AppendEvent(ctx, child, 2, store.Event{Type: "turn_end", Reason: "answer"}); err != nil {
		t.Fatalf("append turn end: %v", err)
	}
	if err := st.FinishTurn(ctx, child, "worker-b", "answer"); err != nil {
		t.Fatalf("FinishTurn: %v", err)
	}

	select {
	case err := <-errCh:
		t.Fatalf("WaitSessionDone: %v", err)
	case got := <-statusCh:
		if got != "idle" {
			t.Fatalf("WaitSessionDone = %q, want idle", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitSessionDone did not return after completion notify")
	}

	result, err := st.SubagentResult(ctx, child)
	if err != nil {
		t.Fatalf("SubagentResult: %v", err)
	}
	if result.Message != "ex-answer" || result.Reason != "answer" || result.Error != "" {
		t.Fatalf("SubagentResult = %+v, want ex-answer/answer/empty", result)
	}
}

func TestCreateSubagentRejectsNestingAndForeignCall(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	parent := prefix + "-parent"
	other := prefix + "-other"
	callEventID := seedParentCall(t, pool, ctx, parent)
	otherCallEventID := seedParentCall(t, pool, ctx, other)

	if _, err := st.CreateSubagent(ctx, parent, otherCallEventID, "reviewer", "ex-prompt", "fuse-test-project"); err == nil {
		t.Fatal("CreateSubagent with foreign call event = nil, want error")
	}

	child, err := st.CreateSubagent(ctx, parent, callEventID, "reviewer", "ex-prompt", "fuse-test-project")
	if err != nil {
		t.Fatalf("CreateSubagent: %v", err)
	}
	if got, err := st.SessionSource(ctx, child); err != nil || got != "subagent" {
		t.Fatalf("SessionSource(child) = %q/%v, want subagent", got, err)
	}
	if got, err := st.SessionSource(ctx, parent); err != nil || got != "manual" {
		t.Fatalf("SessionSource(parent) = %q/%v, want manual", got, err)
	}

	var childCall int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO events (session_id, seq, type) VALUES ($1, 1, 'tool_call') RETURNING id`, child,
	).Scan(&childCall); err != nil {
		t.Fatalf("seed child call event: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO event_tool_call (event_id, event_type, call_id, name, arguments)
		 VALUES ($1, 'tool_call', 'ex_child_call', 'task', '{}')`, childCall,
	); err != nil {
		t.Fatalf("seed child call: %v", err)
	}
	if _, err := st.CreateSubagent(ctx, child, childCall, "reviewer", "ex-prompt", "fuse-test-project"); !errors.Is(err, store.ErrSubagentNesting) {
		t.Fatalf("nested CreateSubagent = %v, want ErrSubagentNesting", err)
	}
}

func TestSessionSourceConstraint(t *testing.T) {
	_, pool, prefix, ctx := testDB(t)
	id := prefix + "-parity"
	if _, err := pool.Exec(ctx,
		`INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id,
	); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET source = 'subagent' WHERE id = $1`, id); err == nil {
		t.Error("subagent without parents = nil, want parity constraint error")
	}
	if _, err := pool.Exec(ctx, `UPDATE sessions SET source = 'other' WHERE id = $1`, id); err == nil {
		t.Error("invalid source = nil, want check constraint error")
	}
}
