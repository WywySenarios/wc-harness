package store_test

import (
	"errors"
	"testing"

	"github.com/WywySenarios/wc-harness/src/store"
)

func validPlanData(name string) []byte {
	return []byte(`{"name":"` + name + `","title":"ex-title","desc":"ex-desc"}`)
}

func TestCreatePlanRenamesCleanSession(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	id := prefix + "-plan"

	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}

	first, renamed, err := st.CreatePlan(ctx, id, store.PlanCreate{
		Type: "quick", Name: "ex-first-plan", Title: "ex-first-title", Description: "ex-first-desc",
		Data: validPlanData("ex-first-plan"),
	})
	if err != nil {
		t.Fatalf("CreatePlan first: %v", err)
	}
	if !renamed {
		t.Fatal("first CreatePlan renamed = false, want true")
	}
	if first.ID == 0 || first.Revision != 1 || first.Inherited {
		t.Fatalf("first summary = %+v", first)
	}
	var sessionName string
	var dirty bool
	if err := pool.QueryRow(ctx, `SELECT name, name_dirty FROM sessions WHERE id = $1`, id).Scan(&sessionName, &dirty); err != nil {
		t.Fatalf("read session name: %v", err)
	}
	if sessionName != "ex-first-title" || dirty {
		t.Fatalf("session name = %q/%v, want ex-first-title/false", sessionName, dirty)
	}

	second, renamed, err := st.CreatePlan(ctx, id, store.PlanCreate{
		Type: "quick", Name: "ex-second-plan", Title: "ex-second-title", Description: "ex-second-desc",
		Data: validPlanData("ex-second-plan"),
	})
	if err != nil {
		t.Fatalf("CreatePlan second: %v", err)
	}
	if !renamed {
		t.Fatal("second CreatePlan renamed = false, want true")
	}
	if _, _, err := st.CreatePlan(ctx, id, store.PlanCreate{
		Type: "quick", Name: "ex-second-plan", Title: "ex-duplicate-title", Description: "ex-duplicate-desc",
		Data: validPlanData("ex-second-plan"),
	}); !errors.Is(err, store.ErrPlanNameConflict) {
		t.Fatalf("duplicate CreatePlan = %v, want ErrPlanNameConflict", err)
	}

	if _, err := pool.Exec(ctx, `UPDATE sessions SET name = 'ex-user-name', name_dirty = true WHERE id = $1`, id); err != nil {
		t.Fatalf("mark session dirty: %v", err)
	}
	third, renamed, err := st.CreatePlan(ctx, id, store.PlanCreate{
		Type: "quick", Name: "ex-third-plan", Title: "ex-third-title", Description: "ex-third-desc",
		Data: validPlanData("ex-third-plan"),
	})
	if err != nil {
		t.Fatalf("CreatePlan third: %v", err)
	}
	if renamed {
		t.Fatal("third CreatePlan renamed = true, want false for user-named session")
	}
	if err := pool.QueryRow(ctx, `SELECT name, name_dirty FROM sessions WHERE id = $1`, id).Scan(&sessionName, &dirty); err != nil {
		t.Fatalf("read dirty session name: %v", err)
	}
	if sessionName != "ex-user-name" || !dirty {
		t.Fatalf("dirty session name = %q/%v, want ex-user-name/true", sessionName, dirty)
	}
	if second.ID == third.ID {
		t.Fatalf("plan ids collide: %d", second.ID)
	}
}

func TestPlansVisibilityReadAndUpdate(t *testing.T) {
	st, pool, prefix, ctx := testDB(t)
	parent := prefix + "-plan-parent"
	callEventID := seedParentCall(t, pool, ctx, parent)
	child, err := st.CreateSubagent(ctx, parent, callEventID, "reviewer", "ex-subagent prompt", "fuse-test-project")
	if err != nil {
		t.Fatalf("CreateSubagent: %v", err)
	}

	parentPlan, _, err := st.CreatePlan(ctx, parent, store.PlanCreate{
		Type: "quick", Name: "ex-parent-plan", Title: "ex-parent-title", Description: "ex-parent-desc",
		Data: validPlanData("ex-parent-plan"),
	})
	if err != nil {
		t.Fatalf("CreatePlan parent: %v", err)
	}
	childPlan, _, err := st.CreatePlan(ctx, child, store.PlanCreate{
		Type: "quick", Name: "ex-child-plan", Title: "ex-child-title", Description: "ex-child-desc",
		Data: validPlanData("ex-child-plan"),
	})
	if err != nil {
		t.Fatalf("CreatePlan child: %v", err)
	}

	parentList, err := st.ListPlans(ctx, parent)
	if err != nil {
		t.Fatalf("ListPlans parent: %v", err)
	}
	if len(parentList) != 1 || parentList[0].ID != parentPlan.ID || parentList[0].Inherited {
		t.Fatalf("parent list = %+v", parentList)
	}

	childList, err := st.ListPlans(ctx, child)
	if err != nil {
		t.Fatalf("ListPlans child: %v", err)
	}
	if len(childList) != 2 {
		t.Fatalf("child list len = %d, want 2", len(childList))
	}
	if childList[0].ID != childPlan.ID || childList[0].Inherited {
		t.Fatalf("child first = %+v, want own plan", childList[0])
	}
	if childList[1].ID != parentPlan.ID || !childList[1].Inherited {
		t.Fatalf("child second = %+v, want inherited parent plan", childList[1])
	}

	record, err := st.ReadPlan(ctx, child, parentPlan.ID)
	if err != nil {
		t.Fatalf("ReadPlan inherited: %v", err)
	}
	if !record.Inherited || string(record.Data) == "" {
		t.Fatalf("ReadPlan inherited = %+v", record)
	}

	if _, err := st.UpdatePlan(ctx, child, parentPlan.ID, parentPlan.Revision, store.PlanUpdate{
		Name: "ex-parent-plan", Title: "ex-hijacked-title", Description: "ex-hijacked-desc", Data: validPlanData("ex-parent-plan"),
	}); !errors.Is(err, store.ErrPlanReadOnly) {
		t.Fatalf("UpdatePlan inherited = %v, want ErrPlanReadOnly", err)
	}

	updated, err := st.UpdatePlan(ctx, parent, parentPlan.ID, parentPlan.Revision, store.PlanUpdate{
		Name: "ex-parent-plan", Title: "ex-edited-title", Description: "ex-edited-desc", Data: validPlanData("ex-parent-plan"),
	})
	if err != nil {
		t.Fatalf("UpdatePlan: %v", err)
	}
	if updated.Revision != 2 || updated.Title != "ex-edited-title" {
		t.Fatalf("updated = %+v", updated)
	}
	var sessionName string
	if err := pool.QueryRow(ctx, `SELECT name FROM sessions WHERE id = $1`, parent).Scan(&sessionName); err != nil {
		t.Fatalf("read parent session name: %v", err)
	}
	if sessionName != "ex-parent-title" {
		t.Fatalf("session renamed on edit = %q, want ex-parent-title", sessionName)
	}
	if _, err := st.UpdatePlan(ctx, parent, parentPlan.ID, parentPlan.Revision, store.PlanUpdate{
		Name: "ex-parent-plan", Title: "ex-stale-title", Description: "ex-stale-desc", Data: validPlanData("ex-parent-plan"),
	}); !errors.Is(err, store.ErrPlanRevisionConflict) {
		t.Fatalf("stale UpdatePlan = %v, want ErrPlanRevisionConflict", err)
	}

	if _, _, err := st.CreatePlan(ctx, parent, store.PlanCreate{
		Type: "quick", Name: "ex-other-plan", Title: "ex-other-title", Description: "ex-other-desc",
		Data: validPlanData("ex-other-plan"),
	}); err != nil {
		t.Fatalf("CreatePlan other: %v", err)
	}
	if _, err := st.UpdatePlan(ctx, parent, parentPlan.ID, updated.Revision, store.PlanUpdate{
		Name: "ex-other-plan", Title: "ex-conflict-title", Description: "ex-conflict-desc", Data: validPlanData("ex-other-plan"),
	}); !errors.Is(err, store.ErrPlanNameConflict) {
		t.Fatalf("duplicate UpdatePlan = %v, want ErrPlanNameConflict", err)
	}

	if _, err := st.ReadPlan(ctx, parent+"-missing", parentPlan.ID); !errors.Is(err, store.ErrPlanNotFound) {
		t.Fatalf("ReadPlan from unknown session = %v, want ErrPlanNotFound", err)
	}
}

func TestPlanConstraints(t *testing.T) {
	_, pool, prefix, ctx := testDB(t)
	id := prefix + "-plan-constraint"
	if _, err := pool.Exec(ctx, `INSERT INTO sessions (id, status, project) VALUES ($1, 'pending', 'fuse-test-project')`, id); err != nil {
		t.Fatalf("seed session: %v", err)
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO plans (session_id, type, name, title, description, data)
		 VALUES ($1, 'unknown', 'ex-bad-type', 'ex-title', 'ex-desc', '{"name":"ex-bad-type"}')`, id,
	); err == nil {
		t.Error("insert with unknown type = nil error, want check constraint error")
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO plans (session_id, type, name, title, description, data)
		 VALUES ($1, 'quick', 'ex-bad-data', 'ex-title', 'ex-desc', '[]')`, id,
	); err == nil {
		t.Error("insert with array data = nil error, want check constraint error")
	}
	if _, err := pool.Exec(ctx,
		`INSERT INTO plans (session_id, type, name, title, description, data)
		 VALUES ($1, 'quick', 'ex-bad-title', '   ', 'ex-desc', '{"name":"ex-bad-title"}')`, id,
	); err == nil {
		t.Error("insert with blank title = nil error, want check constraint error")
	}
}
