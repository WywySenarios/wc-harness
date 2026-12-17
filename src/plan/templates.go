package plan

import (
	"fmt"
	"regexp"
	"strings"
	"text/template"
	"time"
)

var yamlPlainRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 _./()-]*$`)

var renderFuncs = template.FuncMap{
	"yaml":            yamlScalar,
	"yamlList":        yamlList,
	"bullets":         bullets,
	"ticks":           func(value string) string { return "`" + value + "`" },
	"quickSteps":      quickSteps,
	"quickFiles":      quickFiles,
	"tddCycles":       tddCycles,
	"strategistSteps": strategistSteps,
	"timelineTable":   timelineTable,
	"phases":          phasesSection,
	"checkboxes":      checkboxes,
	"riskTable":       riskTable,
}

const quickTemplate = `---
name: {{ yaml .Name }}
type: quick
scope: {{ yaml .Scope }}
desc: {{ yaml .Desc }}
created: {{ .Created }}
last_updated: {{ .LastUpdated }}
---

# {{ .Title }}

> Ephemeral: delete this file when the task completes. The durable record is the code and the edit report.

## Goal

{{ .Goal }}

## Steps

{{ quickSteps .Steps }}
## Files affected

{{ quickFiles .Files }}
## Verification

{{ bullets .Verification }}`

const tddTemplate = `---
name: {{ yaml .Name }}
desc: {{ yaml .Desc }}
cycle_count: {{ .CycleCount }}
cycle_budget: {{ .CycleBudget }}
{{ yamlList "prerequisites" .Prerequisites }}
created: {{ .Created }}
last_updated: {{ .LastUpdated }}
---

# {{ .Title }}

## Overview

{{ .Overview }}

## Non-Goals

{{ bullets .NonGoals }}
## Cycles

{{ tddCycles .Cycles }}
## Risks & Concessions

{{ bullets .Risks }}
## Architecture

{{ .Architecture }}`

const strategistSingleTemplate = `---
name: {{ yaml .Name }}
type: {{ .Type }}
scope: single-repo
desc: {{ yaml .Desc }}
phases: 1
phase_budget: {{ .PhaseBudget }}
artifact_budget: {{ .ArtifactBudget }}
{{ yamlList "prerequisites" .Prerequisites }}
rollback: {{ yaml .Rollback }}
created: {{ .Created }}
last_updated: {{ .LastUpdated }}
---

# {{ .Title }}

## Current State

{{ .CurrentState }}

## Target State

{{ .TargetState }}

## Non-Goals

{{ bullets .NonGoals }}
## Steps

{{ strategistSteps .Steps }}
## Validation

{{ bullets .Validation }}
## Rollback

{{ .RollbackPlan }}`

const strategistCrossTemplate = `---
name: {{ yaml .Name }}
type: {{ .Type }}
scope: cross-repo
desc: {{ yaml .Desc }}
phases: {{ .PhaseCount }}
phase_budget: {{ .PhaseBudget }}
artifact_budget: {{ .ArtifactBudget }}
{{ yamlList "prerequisites" .Prerequisites }}
rollback: {{ yaml .Rollback }}
created: {{ .Created }}
last_updated: {{ .LastUpdated }}
---

# {{ .Title }}

## Current State

{{ .CurrentState }}

## Target State

{{ .TargetState }}

## Non-Goals

{{ bullets .NonGoals }}
## Strategy

{{ .Strategy }}

## Timeline

{{ timelineTable .Timeline }}
## Phases

{{ phases .Phases }}
## End-State Artifact Cleanup

**Remove:**

{{ checkboxes .Cleanup.Remove }}
**Verify:**

{{ checkboxes .Cleanup.Verify }}
## Validation & Sign-off

{{ bullets .ValidationSignoff }}
## Risks & Mitigations

{{ riskTable .Risks }}
## Rollback Plan

{{ .RollbackPlan }}

## Appendix

{{ .Appendix }}`

var (
	quickTmpl            = template.Must(template.New("quick").Funcs(renderFuncs).Parse(quickTemplate))
	tddTmpl              = template.Must(template.New("tdd").Funcs(renderFuncs).Parse(tddTemplate))
	strategistSingleTmpl = template.Must(template.New("strategist-single").Funcs(renderFuncs).Parse(strategistSingleTemplate))
	strategistCrossTmpl  = template.Must(template.New("strategist-cross").Funcs(renderFuncs).Parse(strategistCrossTemplate))
)

type quickView struct {
	*QuickPlan
	Created     string
	LastUpdated string
}

type tddView struct {
	*TDDPlan
	CycleCount  int
	Created     string
	LastUpdated string
}

type strategistSingleView struct {
	*StrategistSinglePlan
	Type        string
	Created     string
	LastUpdated string
}

type strategistCrossView struct {
	*StrategistCrossPlan
	Type        string
	PhaseCount  int
	Created     string
	LastUpdated string
}

// Render turns validated plan data into the Markdown for its type.
func Render(typeName string, data any, createdAt, updatedAt time.Time) (string, error) {
	created := createdAt.UTC().Format(time.RFC3339)
	updated := updatedAt.UTC().Format(time.RFC3339)

	var (
		tmpl *template.Template
		view any
	)
	switch typed := data.(type) {
	case *QuickPlan:
		if typeName != TypeQuick {
			return "", fmt.Errorf("plan type %q does not match quick data", typeName)
		}
		tmpl, view = quickTmpl, quickView{QuickPlan: typed, Created: created, LastUpdated: updated}
	case *TDDPlan:
		if typeName != TypeTDD {
			return "", fmt.Errorf("plan type %q does not match tdd data", typeName)
		}
		tmpl, view = tddTmpl, tddView{TDDPlan: typed, CycleCount: len(typed.Cycles), Created: created, LastUpdated: updated}
	case *StrategistSinglePlan:
		if !isStrategistType(typeName) {
			return "", fmt.Errorf("plan type %q does not match strategist data", typeName)
		}
		tmpl, view = strategistSingleTmpl, strategistSingleView{StrategistSinglePlan: typed, Type: typeName, Created: created, LastUpdated: updated}
	case *StrategistCrossPlan:
		if !isStrategistType(typeName) {
			return "", fmt.Errorf("plan type %q does not match strategist data", typeName)
		}
		tmpl, view = strategistCrossTmpl, strategistCrossView{StrategistCrossPlan: typed, Type: typeName, PhaseCount: len(typed.Phases), Created: created, LastUpdated: updated}
	default:
		return "", fmt.Errorf("unsupported plan data %T", data)
	}

	var out strings.Builder
	if err := tmpl.Execute(&out, view); err != nil {
		return "", fmt.Errorf("render plan: %w", err)
	}
	return strings.TrimRight(out.String(), "\n") + "\n", nil
}

func isStrategistType(typeName string) bool {
	return typeName == TypeMigration || typeName == TypePolicy || typeName == TypeConfig
}

func yamlScalar(value string) string {
	if yamlPlainRE.MatchString(value) {
		return value
	}
	replacer := strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		"\n", `\n`,
		"\r", `\r`,
		"\t", `\t`,
	)
	return `"` + replacer.Replace(value) + `"`
}

func yamlList(name string, items []string) string {
	if len(items) == 0 {
		return name + ": []"
	}
	var out strings.Builder
	out.WriteString(name)
	out.WriteString(":")
	for _, item := range items {
		out.WriteString("\n  - ")
		out.WriteString(yamlScalar(item))
	}
	return out.String()
}

func continuation(value string) string {
	return strings.ReplaceAll(value, "\n", "\n  ")
}

func bullets(items []string) string {
	if len(items) == 0 {
		return "None.\n"
	}
	var out strings.Builder
	for _, item := range items {
		out.WriteString("- ")
		out.WriteString(continuation(item))
		out.WriteString("\n")
	}
	return out.String()
}

func checkboxes(items []string) string {
	if len(items) == 0 {
		return "- [x] None.\n"
	}
	var out strings.Builder
	for _, item := range items {
		out.WriteString("- [ ] ")
		out.WriteString(continuation(item))
		out.WriteString("\n")
	}
	return out.String()
}

func quickSteps(steps []QuickStep) string {
	if len(steps) == 0 {
		return "None.\n"
	}
	blocks := make([]string, 0, len(steps))
	for i, step := range steps {
		var block strings.Builder
		fmt.Fprintf(&block, "%d. %s", i+1, step.Action)
		for _, detail := range step.Details {
			block.WriteString("\n   - ")
			block.WriteString(continuation(detail))
		}
		blocks = append(blocks, block.String())
	}
	return strings.Join(blocks, "\n\n") + "\n"
}

func quickFiles(files []QuickFile) string {
	if len(files) == 0 {
		return "None.\n"
	}
	var out strings.Builder
	for _, file := range files {
		fmt.Fprintf(&out, "- `%s` — %s\n", file.Path, continuation(file.Change))
	}
	return out.String()
}

func tddCycles(cycles []TDDCycle) string {
	if len(cycles) == 0 {
		return "None.\n"
	}
	blocks := make([]string, 0, len(cycles))
	for _, cycle := range cycles {
		var block strings.Builder
		fmt.Fprintf(&block, "### %s [%s]\n\n%s", cycle.Title, cycle.Mode, cycle.Description)
		if len(cycle.Properties) > 0 {
			block.WriteString("\n\n")
			for i, property := range cycle.Properties {
				fmt.Fprintf(&block, "%d. %s", i+1, property.Description)
				for _, test := range property.Tests {
					fmt.Fprintf(&block, "\n   - `%s`: %s", test.File, continuation(test.Assertion))
				}
				if i < len(cycle.Properties)-1 {
					block.WriteString("\n")
				}
			}
		}
		blocks = append(blocks, block.String())
	}
	return strings.Join(blocks, "\n\n") + "\n"
}

func strategistSteps(steps []StrategistStep) string {
	if len(steps) == 0 {
		return "None.\n"
	}
	blocks := make([]string, 0, len(steps))
	for i, step := range steps {
		var block strings.Builder
		fmt.Fprintf(&block, "%d. %s", i+1, step.Action)
		fmt.Fprintf(&block, "\n   - **Locations:** %s", locations(step.Locations))
		if step.Pattern != "" {
			fmt.Fprintf(&block, "\n   - **Pattern:** %s", continuation(step.Pattern))
		}
		blocks = append(blocks, block.String())
	}
	return strings.Join(blocks, "\n\n") + "\n"
}

func timelineTable(rows []StrategistTimeline) string {
	if len(rows) == 0 {
		return "None.\n"
	}
	var out strings.Builder
	out.WriteString("| Phase | Estimated duration | Deadline | Dependencies |\n")
	out.WriteString("| ----- | ------------------ | -------- | ------------ |\n")
	for _, row := range rows {
		fmt.Fprintf(&out, "| %s | %s | %s | %s |\n",
			cell(row.Phase), cell(row.Duration), cellOrDash(row.Deadline), cellOrDash(row.Dependencies))
	}
	return out.String()
}

func phasesSection(phases []StrategistPhase) string {
	if len(phases) == 0 {
		return "None.\n"
	}
	blocks := make([]string, 0, len(phases))
	for i, phase := range phases {
		var block strings.Builder
		fmt.Fprintf(&block, "### Phase %d: %s [%s]\n\n%s\n\n**Actions:**\n\n", i+1, phase.Title, phase.Mode, phase.Description)
		if len(phase.Actions) == 0 {
			block.WriteString("None.\n")
		} else {
			for j, action := range phase.Actions {
				fmt.Fprintf(&block, "%d. %s\n   - **Locations:** %s\n   - **Pattern:** %s\n",
					j+1, action.Action, locations(action.Locations), continuation(action.Pattern))
			}
		}
		block.WriteString("\n**Validation:**\n\n")
		block.WriteString(bullets(phase.Validation))
		block.WriteString("\n**Rollback:**\n\n")
		block.WriteString(bullets(phase.Rollback))
		blocks = append(blocks, strings.TrimRight(block.String(), "\n"))
	}
	return strings.Join(blocks, "\n\n") + "\n"
}

func riskTable(risks []StrategistRisk) string {
	if len(risks) == 0 {
		return "None.\n"
	}
	var out strings.Builder
	out.WriteString("| # | Risk | Likelihood | Impact | Mitigation |\n")
	out.WriteString("| - | ---- | ---------- | ------ | ---------- |\n")
	for i, risk := range risks {
		fmt.Fprintf(&out, "| %d | %s | %s | %s | %s |\n",
			i+1, cell(risk.Risk), cell(risk.Likelihood), cell(risk.Impact), cell(risk.Mitigation))
	}
	return out.String()
}

func locations(values []string) string {
	if len(values) == 0 {
		return "—"
	}
	parts := make([]string, 0, len(values))
	for _, value := range values {
		parts = append(parts, continuation(value))
	}
	return strings.Join(parts, ", ")
}

func cell(value string) string {
	value = strings.ReplaceAll(value, "\r\n", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	value = strings.ReplaceAll(value, "\r", " ")
	return strings.ReplaceAll(value, "|", `\|`)
}

func cellOrDash(value string) string {
	if strings.TrimSpace(value) == "" {
		return "—"
	}
	return cell(value)
}
