package task_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/WywySenarios/wc-harness/src/store"
	"github.com/WywySenarios/wc-harness/src/task"
	"github.com/WywySenarios/wc-harness/src/tools"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestTaskRejectsInvalidArguments(t *testing.T) {
	tool := task.Tool(task.Config{})
	cases := []struct {
		name string
		args string
		want string
	}{
		{"missing subagent", `{"prompt":"ex"}`, "subagent_type is required"},
		{"missing prompt", `{"subagent_type":"reviewer"}`, "prompt is required"},
		{"unknown field", `{"subagent_type":"reviewer","prompt":"ex","extra":1}`, "unknown field"},
		{"too long prompt", fmt.Sprintf(`{"subagent_type":"reviewer","prompt":%q}`, strings.Repeat("x", (64<<10)+1)), "longer than"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := tool.Run(context.Background(), ".", tc.args)
			if err != nil {
				t.Fatalf("Run error: %v", err)
			}
			if result.ExitCode == 0 || !strings.Contains(result.Stderr, tc.want) {
				t.Fatalf("result = %+v, want exit!=0 and stderr containing %q", result, tc.want)
			}
		})
	}
}

func testStore(t *testing.T) (*store.Store, *pgxpool.Pool, string, context.Context) {
	t.Helper()
	host := os.Getenv("DATABASE_HOST")
	portRaw := os.Getenv("DATABASE_PORT")
	database := os.Getenv("DATABASE_NAME")
	user := os.Getenv("DATABASE_APP_USERNAME")
	password := os.Getenv("DATABASE_APP_PASSWORD")
	if host == "" || portRaw == "" || database == "" || user == "" || password == "" {
		t.Skip("database env vars are not set")
	}
	port, err := strconv.Atoi(portRaw)
	if err != nil || port < 1 || port > 65535 {
		t.Fatalf("DATABASE_PORT = %q", portRaw)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	cfg := store.Config{Host: host, Port: uint16(port), Database: database, User: user, Password: password}
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	poolConfig, err := pgxpool.ParseConfig("")
	if err != nil {
		t.Fatalf("parse pool config: %v", err)
	}
	poolConfig.ConnConfig.Host = host
	poolConfig.ConnConfig.Port = uint16(port)
	poolConfig.ConnConfig.Database = database
	poolConfig.ConnConfig.User = user
	poolConfig.ConnConfig.Password = password
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	prefix := fmt.Sprintf("ex-task-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanup, `DELETE FROM sessions WHERE id LIKE $1`, prefix+"%"); err != nil {
			t.Errorf("cleanup: %v", err)
		}
		pool.Close()
		st.Close()
	})
	return st, pool, prefix, ctx
}

func testAgentsDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	roster := `agents:
  - name: scribe
    description: manual only
    subagent: false
    primary: true
    prompt:
      - scribe.md
  - name: reviewer
    description: review
    subagent: true
    primary: true
    prompt:
      - reviewer.md
`
	if err := os.WriteFile(filepath.Join(dir, "agents.yaml"), []byte(roster), 0o644); err != nil {
		t.Fatalf("write roster: %v", err)
	}
	return dir
}

func seedParent(t *testing.T, pool *pgxpool.Pool, ctx context.Context, id string) int64 {
	t.Helper()
	if _, err := pool.Exec(ctx,
		`INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id,
	); err != nil {
		t.Fatalf("seed parent: %v", err)
	}
	var eventID int64
	if err := pool.QueryRow(ctx,
		`INSERT INTO events (session_id, seq, type) VALUES ($1, 0, 'tool_call') RETURNING id`, id,
	).Scan(&eventID); err != nil {
		t.Fatalf("seed tool call event: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO event_tool_call (event_id, event_type, call_id, name, arguments)
		 VALUES ($1, 'tool_call', 'call-1', 'task', '{}')`, eventID,
	); err != nil {
		t.Fatalf("seed tool call: %v", err)
	}
	return eventID
}

func TestTaskRejectsNonSubagent(t *testing.T) {
	st, pool, prefix, ctx := testStore(t)
	parent := prefix + "-parent"
	callEventID := seedParent(t, pool, ctx, parent)
	agents := testAgentsDir(t)

	parentTool := task.Tool(task.Config{
		ParentSessionID: parent,
		AgentsDir:       agents,
		Store:           st,
		CallEventID:     func(string) (int64, bool) { return callEventID, true },
	})
	callCtx := tools.WithCallID(ctx, "call-1")

	result, err := parentTool.Run(callCtx, ".", `{"subagent_type":"scribe","prompt":"ex"}`)
	if err != nil {
		t.Fatalf("Run non-subagent: %v", err)
	}
	if result.ExitCode == 0 || !strings.Contains(result.Stderr, "not available as a subagent") {
		t.Fatalf("non-subagent result = %+v", result)
	}
}

func TestTaskRejectsNestedSubagent(t *testing.T) {
	st, pool, prefix, ctx := testStore(t)
	parent := prefix + "-parent"
	callEventID := seedParent(t, pool, ctx, parent)
	agents := testAgentsDir(t)

	child, err := st.CreateSubagent(ctx, parent, callEventID, "reviewer", "ex", "fuse-test-project")
	if err != nil {
		t.Fatalf("CreateSubagent: %v", err)
	}
	childTool := task.Tool(task.Config{
		ParentSessionID: child,
		AgentsDir:       agents,
		Store:           st,
		CallEventID:     func(string) (int64, bool) { return callEventID, true },
	})
	result, err := childTool.Run(tools.WithCallID(ctx, "call-1"), ".", `{"subagent_type":"reviewer","prompt":"ex"}`)
	if err != nil {
		t.Fatalf("Run nested: %v", err)
	}
	if result.ExitCode == 0 || !strings.Contains(result.Stderr, "cannot invoke subagents") {
		t.Fatalf("nested result = %+v", result)
	}
}

func TestTaskRunsSubagentSession(t *testing.T) {
	st, pool, prefix, ctx := testStore(t)
	parent := prefix + "-parent"
	callEventID := seedParent(t, pool, ctx, parent)
	agents := testAgentsDir(t)
	tool := task.Tool(task.Config{
		ParentSessionID: parent,
		AgentsDir:       agents,
		Store:           st,
		CallEventID:     func(string) (int64, bool) { return callEventID, true },
	})

	type outcome struct {
		result tools.Result
		err    error
	}
	done := make(chan outcome, 1)
	runCtx, cancel := context.WithTimeout(tools.WithCallID(ctx, "call-1"), 15*time.Second)
	defer cancel()
	go func() {
		result, err := tool.Run(runCtx, ".", `{"subagent_type":"reviewer","prompt":"ex-prompt"}`)
		done <- outcome{result, err}
	}()

	var childID string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		err := pool.QueryRow(ctx, `SELECT id FROM sessions WHERE parent_session_id = $1`, parent).Scan(&childID)
		if err == nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if childID == "" {
		t.Fatal("child session was not created")
	}
	if claimed, err := st.ClaimSession(ctx, childID, "ex-model", "worker-b"); err != nil || !claimed {
		t.Fatalf("ClaimSession(child) = %v/%v", claimed, err)
	}
	if _, err := st.AppendEvent(ctx, childID, 1, store.Event{Type: "assistant_message", Text: "ex-child-answer"}); err != nil {
		t.Fatalf("append answer: %v", err)
	}
	if _, err := st.AppendEvent(ctx, childID, 2, store.Event{Type: "turn_end", Reason: "answer"}); err != nil {
		t.Fatalf("append turn end: %v", err)
	}
	if err := st.FinishTurn(ctx, childID, "worker-b", "answer"); err != nil {
		t.Fatalf("FinishTurn: %v", err)
	}

	select {
	case out := <-done:
		if out.err != nil {
			t.Fatalf("Run: %v", out.err)
		}
		if out.result.ExitCode != 0 || !strings.Contains(out.result.Stdout, "ex-child-answer") || !strings.Contains(out.result.Stdout, childID) {
			t.Fatalf("result = %+v, want exit 0 with child answer and id", out.result)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("task tool did not return")
	}
}
