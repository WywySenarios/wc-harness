package plan_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/WywySenarios/wc-harness/src/plan"
)

const quickJSON = `{
  "name": "ex-quick-plan",
  "title": "ex-quick-title",
  "desc": "ex-quick-desc.",
  "scope": "ex-quick-scope",
  "goal": "ex-quick-goal.",
  "steps": [
    {"action": "ex-quick-action-1", "details": ["ex-quick-detail-1", "ex-quick-detail-2"]},
    {"action": "ex-quick-action-2"}
  ],
  "files": [
    {"path": "ex-quick-file.go", "change": "ex-quick-change."}
  ],
  "verification": ["ex-quick-verify"]
}`

const tddJSON = `{
  "name": "ex-tdd-plan",
  "title": "ex-tdd-title",
  "desc": "ex-tdd-desc.",
  "cycle_budget": 2,
  "prerequisites": ["ex-tdd-prerequisite"],
  "overview": "ex-tdd-overview.",
  "non_goals": ["ex-tdd-non-goal"],
  "cycles": [
    {
      "title": "ex-tdd-cycle",
      "mode": "ephemeral",
      "description": "ex-tdd-cycle-desc.",
      "properties": [
        {
          "description": "ex-tdd-property-1",
          "tests": [{"file": "ex-tdd_test.go", "assertion": "ex-tdd-assertion-1"}]
        },
        {
          "description": "ex-tdd-property-2",
          "tests": [{"file": "ex-tdd_test.go", "assertion": "ex-tdd-assertion-2"}]
        }
      ]
    }
  ],
  "risks": ["ex-tdd-risk"],
  "architecture": "ex-tdd-architecture."
}`

const singleJSON = `{
  "name": "ex-single-plan",
  "title": "ex-single-title",
  "desc": "ex-single-desc.",
  "scope": "single-repo",
  "phase_budget": 3,
  "artifact_budget": 0,
  "prerequisites": [],
  "rollback": "automatic",
  "current_state": "ex-single-current.",
  "target_state": "ex-single-target.",
  "non_goals": [],
  "steps": [
    {"action": "ex-single-step", "locations": ["ex-single-a.go", "ex-single-b.go"], "pattern": "ex-single-before -> ex-single-after"}
  ],
  "validation": ["ex-single-validation"],
  "rollback_plan": "ex-single-rollback."
}`

const crossJSON = `{
  "name": "ex-cross-plan",
  "title": "ex-cross-title",
  "desc": "ex-cross-desc.",
  "scope": "cross-repo",
  "phase_budget": 2,
  "artifact_budget": 1,
  "prerequisites": ["ex-cross-prerequisite"],
  "rollback": "manual",
  "current_state": "ex-cross-current.",
  "target_state": "ex-cross-target.",
  "non_goals": ["ex-cross-non-goal"],
  "strategy": "ex-cross-strategy.",
  "timeline": [{"phase": "ex-cross-phase-1", "duration": "ex-cross-duration", "deadline": "ex-cross-deadline", "dependencies": "ex-cross-dependency"}],
  "phases": [
    {
      "title": "ex-cross-phase",
      "mode": "ephemeral",
      "description": "ex-cross-phase-desc.",
      "actions": [
        {"action": "ex-cross-action", "locations": ["ex-cross-path"], "pattern": "ex-cross-before -> ex-cross-after"}
      ],
      "validation": ["ex-cross-phase-validation"],
      "rollback": ["ex-cross-phase-rollback"]
    }
  ],
  "cleanup": {"remove": ["ex-cross-remove"], "verify": ["ex-cross-verify"]},
  "validation_signoff": ["ex-cross-signoff"],
  "risks": [{"risk": "ex-cross-risk", "likelihood": "M", "impact": "H", "mitigation": "ex-cross-mitigation"}],
  "rollback_plan": "ex-cross-rollback.",
  "appendix": "ex-cross-appendix"
}`

func TestParseValidPlans(t *testing.T) {
	tests := []struct {
		typeName string
		raw      string
		name     string
		title    string
	}{
		{plan.TypeQuick, quickJSON, "ex-quick-plan", "ex-quick-title"},
		{plan.TypeTDD, tddJSON, "ex-tdd-plan", "ex-tdd-title"},
		{plan.TypeMigration, singleJSON, "ex-single-plan", "ex-single-title"},
		{plan.TypePolicy, crossJSON, "ex-cross-plan", "ex-cross-title"},
	}
	for _, tt := range tests {
		t.Run(tt.typeName, func(t *testing.T) {
			validated, err := plan.Parse(tt.typeName, []byte(tt.raw))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			if validated.Type != tt.typeName || validated.Name != tt.name || validated.Title != tt.title {
				t.Fatalf("validated = %s/%s/%s", validated.Type, validated.Name, validated.Title)
			}
			if validated.Description == "" {
				t.Fatal("description is empty")
			}
			var decoded map[string]any
			if err := json.Unmarshal(validated.JSON, &decoded); err != nil {
				t.Fatalf("normalized JSON: %v", err)
			}
		})
	}
}

func TestParseRejectsInvalidPlans(t *testing.T) {
	tests := []struct {
		name     string
		typeName string
		raw      string
	}{
		{"not object", plan.TypeQuick, `[]`},
		{"unknown type", "other", quickJSON},
		{"bad slug", plan.TypeQuick, strings.Replace(quickJSON, `"ex-quick-plan"`, `"ex-Bad"`, 1)},
		{"blank title", plan.TypeQuick, strings.Replace(quickJSON, `"ex-quick-title"`, `"   "`, 1)},
		{"long title", plan.TypeQuick, strings.Replace(quickJSON, `"ex-quick-title"`, `"ex-`+strings.Repeat("a", 98)+`"`, 1)},
		{"wrong string type", plan.TypeQuick, strings.Replace(quickJSON, `"title": "ex-quick-title"`, `"title": 42`, 1)},
		{"wrong int type", plan.TypeTDD, strings.Replace(tddJSON, `"cycle_budget": 2`, `"cycle_budget": "2"`, 1)},
		{"fractional int", plan.TypeTDD, strings.Replace(tddJSON, `"cycle_budget": 2`, `"cycle_budget": 2.5`, 1)},
		{"zero budget", plan.TypeTDD, strings.Replace(tddJSON, `"cycle_budget": 2`, `"cycle_budget": 0`, 1)},
		{"negative artifacts", plan.TypeMigration, strings.Replace(singleJSON, `"artifact_budget": 0`, `"artifact_budget": -1`, 1)},
		{"invalid mode", plan.TypeTDD, strings.Replace(tddJSON, `"ephemeral"`, `"ex-forever"`, 1)},
		{"unknown top-level key", plan.TypeQuick, strings.Replace(quickJSON, `"goal":`, `"extra": true, "goal":`, 1)},
		{"unknown nested key", plan.TypeQuick, strings.Replace(quickJSON, `"action": "ex-quick-action-2"`, `"action": "ex-quick-action-2", "extra": true`, 1)},
		{"missing array", plan.TypeQuick, strings.Replace(quickJSON, `"verification": ["ex-quick-verify"]`, `"verification": null`, 1)},
		{"wrong array type", plan.TypeQuick, strings.Replace(quickJSON, `["ex-quick-verify"]`, `"ex-quick-verify"`, 1)},
		{"invalid scope", plan.TypeMigration, strings.Replace(singleJSON, `"scope": "single-repo"`, `"scope": "ex-local"`, 1)},
		{"single-repo with cross fields", plan.TypeMigration, strings.Replace(singleJSON, `"steps":`, `"strategy": "ex-cross", "steps":`, 1)},
		{"cross-repo missing strategy", plan.TypeMigration, strings.Replace(crossJSON, `"strategy": "ex-cross-strategy.",`, ``, 1)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := plan.Parse(tt.typeName, []byte(tt.raw)); err == nil {
				t.Fatal("Parse succeeded, want validation error")
			}
		})
	}
}

func TestApplyMergePatch(t *testing.T) {
	existing := []byte(`{"name":"ex-name","title":"ex-title-a","steps":[{"action":"ex-action-1"}],"extra":{"keep":1,"drop":2}}`)
	patch := []byte(`{"title":"ex-title-b","steps":[{"action":"ex-action-2"}],"extra":{"drop":null,"add":3}}`)
	merged, err := plan.ApplyMergePatch(existing, patch)
	if err != nil {
		t.Fatalf("ApplyMergePatch: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(merged, &got); err != nil {
		t.Fatalf("merged JSON: %v", err)
	}
	if got["title"] != "ex-title-b" {
		t.Errorf("title = %v, want ex-title-b", got["title"])
	}
	steps, ok := got["steps"].([]any)
	if !ok || len(steps) != 1 || steps[0].(map[string]any)["action"] != "ex-action-2" {
		t.Errorf("steps = %#v, want replacement with ex-action-2", got["steps"])
	}
	extra := got["extra"].(map[string]any)
	if _, exists := extra["drop"]; exists {
		t.Errorf("extra.drop still present: %#v", extra)
	}
	if extra["keep"] != float64(1) || extra["add"] != float64(3) {
		t.Errorf("extra = %#v", extra)
	}
}

func TestApplyMergePatchRejectsNonObjects(t *testing.T) {
	if _, err := plan.ApplyMergePatch([]byte(`{}`), []byte(`[]`)); err == nil {
		t.Fatal("array patch succeeded")
	}
	if _, err := plan.ApplyMergePatch([]byte(`[]`), []byte(`{}`)); err == nil {
		t.Fatal("array target succeeded")
	}
}
