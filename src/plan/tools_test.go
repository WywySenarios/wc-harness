package plan_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/WywySenarios/wc-harness/src/plan"
	"github.com/WywySenarios/wc-harness/src/store"
	"github.com/WywySenarios/wc-harness/src/tools"
	"github.com/jackc/pgx/v5/pgxpool"
)

func planTestDB(t *testing.T) (*store.Store, *pgxpool.Pool, string, context.Context) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)

	cfg := store.Config{Host: host, Port: uint16(port), Database: database, User: user, Password: password}
	st, err := store.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	poolConfig, err := pgxpool.ParseConfig("")
	if err != nil {
		st.Close()
		t.Fatalf("parse pool config: %v", err)
	}
	poolConfig.ConnConfig.Host = host
	poolConfig.ConnConfig.Port = uint16(port)
	poolConfig.ConnConfig.Database = database
	poolConfig.ConnConfig.User = user
	poolConfig.ConnConfig.Password = password
	pool, err := pgxpool.NewWithConfig(ctx, poolConfig)
	if err != nil {
		st.Close()
		t.Fatalf("pool: %v", err)
	}
	prefix := fmt.Sprintf("ex-plan-%d", time.Now().UnixNano())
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

func planTool(t *testing.T, ts []tools.Tool, name string) tools.Tool {
	t.Helper()
	for _, tool := range ts {
		if tool.Name == name {
			return tool
		}
	}
	t.Fatalf("tool %q not found", name)
	return tools.Tool{}
}

func TestPlanToolsRoundTrip(t *testing.T) {
	st, pool, prefix, ctx := planTestDB(t)
	session := prefix + "-tools"
	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project, inactive_since, inactivity_reason) VALUES ($1, 'idle', 'fuse-test-project', now(), 'answer')`, session); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	ts := plan.Tools(plan.Config{SessionID: session, Store: st})
	create := planTool(t, ts, plan.CreateToolName)
	read := planTool(t, ts, plan.ReadToolName)
	list := planTool(t, ts, plan.ListToolName)
	edit := planTool(t, ts, plan.EditToolName)

	created, err := create.Run(ctx, ".", `{"type":"quick","plan":`+quickJSON+`}`)
	if err != nil {
		t.Fatalf("create Run: %v", err)
	}
	if created.ExitCode != 0 {
		t.Fatalf("create failed: %s", created.Stderr)
	}
	var createMeta struct {
		ID             int64 `json:"id"`
		Revision       int64 `json:"revision"`
		SessionRenamed bool  `json:"session_renamed"`
	}
	if err := json.Unmarshal([]byte(created.Stdout), &createMeta); err != nil {
		t.Fatalf("decode create result: %v", err)
	}
	if createMeta.ID == 0 || createMeta.Revision != 1 || !createMeta.SessionRenamed {
		t.Fatalf("create metadata = %+v", createMeta)
	}

	record, err := st.ReadPlan(ctx, session, createMeta.ID)
	if err != nil {
		t.Fatalf("ReadPlan: %v", err)
	}
	validated, err := plan.Parse(record.Type, record.Data)
	if err != nil {
		t.Fatalf("Parse stored plan: %v", err)
	}
	wantMarkdown, err := plan.Render(record.Type, validated.Data, record.CreatedAt, record.UpdatedAt)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	readResult, err := read.Run(ctx, ".", fmt.Sprintf(`{"plan_id":%d}`, createMeta.ID))
	if err != nil {
		t.Fatalf("read Run: %v", err)
	}
	if readResult.ExitCode != 0 || readResult.Stdout != wantMarkdown {
		t.Fatalf("read = %d\n%s\nwant\n%s", readResult.ExitCode, readResult.Stderr, wantMarkdown)
	}

	listResult, err := list.Run(ctx, ".", `{}`)
	if err != nil {
		t.Fatalf("list Run: %v", err)
	}
	if listResult.ExitCode != 0 || !strings.Contains(listResult.Stdout, "ex-quick-title") || !strings.Contains(listResult.Stdout, "# Plans") {
		t.Fatalf("list stdout = %q", listResult.Stdout)
	}

	editResult, err := edit.Run(ctx, ".", fmt.Sprintf(`{"plan_id":%d,"changes":{"title":"ex-edited-title","goal":"ex-edited-goal","steps":[{"action":"ex-edited-action"}],"files":[{"path":"ex-edited-file.go","change":"ex-edited-change."}],"verification":["ex-edited-verify"]}}`, createMeta.ID))
	if err != nil {
		t.Fatalf("edit Run: %v", err)
	}
	if editResult.ExitCode != 0 {
		t.Fatalf("edit failed: %s", editResult.Stderr)
	}
	var editMeta struct {
		ID       int64 `json:"id"`
		Revision int64 `json:"revision"`
	}
	if err := json.Unmarshal([]byte(editResult.Stdout), &editMeta); err != nil {
		t.Fatalf("decode edit result: %v", err)
	}
	if editMeta.ID != createMeta.ID || editMeta.Revision != 2 {
		t.Fatalf("edit metadata = %+v", editMeta)
	}
	editedRead, err := read.Run(ctx, ".", fmt.Sprintf(`{"plan_id":%d}`, createMeta.ID))
	if err != nil {
		t.Fatalf("read after edit: %v", err)
	}
	if editedRead.ExitCode != 0 || !strings.Contains(editedRead.Stdout, "# ex-edited-title") || !strings.Contains(editedRead.Stdout, "1. ex-edited-action") || strings.Contains(editedRead.Stdout, "ex-quick-detail-1") {
		t.Fatalf("edited read = %d\n%s", editedRead.ExitCode, editedRead.Stdout)
	}
	var sessionName string
	if err := pool.QueryRow(ctx, `SELECT name FROM sessions WHERE id = $1`, session).Scan(&sessionName); err != nil {
		t.Fatalf("read session name: %v", err)
	}
	if sessionName != "ex-quick-title" {
		t.Fatalf("session name after edit = %q, want original auto-name", sessionName)
	}
}

func TestPlanToolsRejectInvalidInput(t *testing.T) {
	st, pool, prefix, ctx := planTestDB(t)
	session := prefix + "-bad"
	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project, inactive_since, inactivity_reason) VALUES ($1, 'idle', 'fuse-test-project', now(), 'answer')`, session); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	ts := plan.Tools(plan.Config{SessionID: session, Store: st})
	create := planTool(t, ts, plan.CreateToolName)
	edit := planTool(t, ts, plan.EditToolName)
	read := planTool(t, ts, plan.ReadToolName)
	list := planTool(t, ts, plan.ListToolName)

	created, err := create.Run(ctx, ".", `{"type":"quick","plan":`+quickJSON+`}`)
	if err != nil || created.ExitCode != 0 {
		t.Fatalf("create = %v/%d/%s", err, created.ExitCode, created.Stderr)
	}
	var meta struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(created.Stdout), &meta); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name string
		tool tools.Tool
		args string
	}{
		{"duplicate name", create, `{"type":"quick","plan":` + quickJSON + `}`},
		{"unknown wrapper field", create, `{"type":"quick","plan":` + quickJSON + `,"extra":true}`},
		{"invalid plan", create, `{"type":"quick","plan":{"name":"ex-bad"}}`},
		{"edit type", edit, fmt.Sprintf(`{"plan_id":%d,"changes":{"type":"tdd"}}`, meta.ID)},
		{"edit blank title", edit, fmt.Sprintf(`{"plan_id":%d,"changes":{"title":"   "}}`, meta.ID)},
		{"edit unknown id", edit, `{"plan_id":999999999,"changes":{"title":"X"}}`},
		{"read missing id", read, `{}`},
		{"read unknown id", read, `{"plan_id":999999999}`},
		{"unknown read field", read, `{"plan_id":1,"extra":true}`},
		{"unknown list field", list, `{"extra":true}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := tt.tool.Run(ctx, ".", tt.args)
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if result.ExitCode == 0 {
				t.Fatalf("Run succeeded: %s", result.Stdout)
			}
		})
	}
}
