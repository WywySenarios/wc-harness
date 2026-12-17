package plan_test

import (
	"strings"
	"testing"
	"time"

	"github.com/WywySenarios/wc-harness/src/plan"
)

const tick = "§"

func TestRenderPlans(t *testing.T) {
	created := time.Date(2026, 12, 16, 16, 0, 0, 0, time.UTC)
	updated := time.Date(2026, 12, 16, 17, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		typeName string
		raw      string
		want     string
	}{
		{
			name:     "quick",
			typeName: plan.TypeQuick,
			raw:      quickJSON,
			want: `---
name: ex-quick-plan
type: quick
scope: ex-quick-scope
desc: ex-quick-desc.
created: 2026-12-16T16:00:00Z
last_updated: 2026-12-16T17:00:00Z
---

# ex-quick-title

> Ephemeral: delete this file when the task completes. The durable record is the code and the edit report.

## Goal

ex-quick-goal.

## Steps

1. ex-quick-action-1
   - ex-quick-detail-1
   - ex-quick-detail-2

2. ex-quick-action-2

## Files affected

- §ex-quick-file.go§ — ex-quick-change.

## Verification

- ex-quick-verify
`,
		},
		{
			name:     "tdd",
			typeName: plan.TypeTDD,
			raw:      tddJSON,
			want: `---
name: ex-tdd-plan
desc: ex-tdd-desc.
cycle_count: 1
cycle_budget: 2
prerequisites:
  - ex-tdd-prerequisite
created: 2026-12-16T16:00:00Z
last_updated: 2026-12-16T17:00:00Z
---

# ex-tdd-title

## Overview

ex-tdd-overview.

## Non-Goals

- ex-tdd-non-goal

## Cycles

### ex-tdd-cycle [ephemeral]

ex-tdd-cycle-desc.

1. ex-tdd-property-1
   - §ex-tdd_test.go§: ex-tdd-assertion-1
2. ex-tdd-property-2
   - §ex-tdd_test.go§: ex-tdd-assertion-2

## Risks & Concessions

- ex-tdd-risk

## Architecture

ex-tdd-architecture.
`,
		},
		{
			name:     "strategist single-repo",
			typeName: plan.TypeMigration,
			raw:      singleJSON,
			want: `---
name: ex-single-plan
type: migration
scope: single-repo
desc: ex-single-desc.
phases: 1
phase_budget: 3
artifact_budget: 0
prerequisites: []
rollback: automatic
created: 2026-12-16T16:00:00Z
last_updated: 2026-12-16T17:00:00Z
---

# ex-single-title

## Current State

ex-single-current.

## Target State

ex-single-target.

## Non-Goals

None.

## Steps

1. ex-single-step
   - **Locations:** ex-single-a.go, ex-single-b.go
   - **Pattern:** ex-single-before -> ex-single-after

## Validation

- ex-single-validation

## Rollback

ex-single-rollback.
`,
		},
		{
			name:     "strategist cross-repo",
			typeName: plan.TypeMigration,
			raw:      crossJSON,
			want: `---
name: ex-cross-plan
type: migration
scope: cross-repo
desc: ex-cross-desc.
phases: 1
phase_budget: 2
artifact_budget: 1
prerequisites:
  - ex-cross-prerequisite
rollback: manual
created: 2026-12-16T16:00:00Z
last_updated: 2026-12-16T17:00:00Z
---

# ex-cross-title

## Current State

ex-cross-current.

## Target State

ex-cross-target.

## Non-Goals

- ex-cross-non-goal

## Strategy

ex-cross-strategy.

## Timeline

| Phase | Estimated duration | Deadline | Dependencies |
| ----- | ------------------ | -------- | ------------ |
| ex-cross-phase-1 | ex-cross-duration | ex-cross-deadline | ex-cross-dependency |

## Phases

### Phase 1: ex-cross-phase [ephemeral]

ex-cross-phase-desc.

**Actions:**

1. ex-cross-action
   - **Locations:** ex-cross-path
   - **Pattern:** ex-cross-before -> ex-cross-after

**Validation:**

- ex-cross-phase-validation

**Rollback:**

- ex-cross-phase-rollback

## End-State Artifact Cleanup

**Remove:**

- [ ] ex-cross-remove

**Verify:**

- [ ] ex-cross-verify

## Validation & Sign-off

- ex-cross-signoff

## Risks & Mitigations

| # | Risk | Likelihood | Impact | Mitigation |
| - | ---- | ---------- | ------ | ---------- |
| 1 | ex-cross-risk | M | H | ex-cross-mitigation |

## Rollback Plan

ex-cross-rollback.

## Appendix

ex-cross-appendix
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			validated, err := plan.Parse(tt.typeName, []byte(tt.raw))
			if err != nil {
				t.Fatalf("Parse: %v", err)
			}
			got, err := plan.Render(tt.typeName, validated.Data, created, updated)
			if err != nil {
				t.Fatalf("Render: %v", err)
			}
			want := strings.ReplaceAll(tt.want, tick, "`")
			if got != want {
				t.Fatalf("render mismatch\n--- got ---\n%s\n--- want ---\n%s", got, want)
			}
		})
	}
}
