// Package plan validates, renders, and exposes session-owned plans.
package plan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	z "github.com/Oudwins/zog"
	"github.com/Oudwins/zog/parsers/zjson"
)

// Plan types stored in plans.type.
const (
	TypeQuick     = "quick"
	TypeTDD       = "tdd"
	TypeMigration = "migration"
	TypePolicy    = "policy"
	TypeConfig    = "config"
)

// MaxDataBytes is the maximum size of a plan JSON document.
const MaxDataBytes = 64 << 10

// Types is the closed set of plan types.
var Types = []string{TypeQuick, TypeTDD, TypeMigration, TypePolicy, TypeConfig}

var (
	slugRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

	quickSchema = z.Struct(z.Shape{
		"Name":         nameSchema(),
		"Title":        titleSchema(),
		"Desc":         requiredText(),
		"Scope":        requiredText(),
		"Goal":         requiredText(),
		"Steps":        z.Slice(quickStepSchema(), z.WithCoercer(strictSlice)).Required(),
		"Files":        z.Slice(z.Struct(z.Shape{"Path": requiredText(), "Change": requiredText()}).Strict(), z.WithCoercer(strictSlice)).Required(),
		"Verification": textList(),
	}).Strict()

	tddSchema = z.Struct(z.Shape{
		"Name":          nameSchema(),
		"Title":         titleSchema(),
		"Desc":          requiredText(),
		"CycleBudget":   positiveInt(),
		"Prerequisites": textList(),
		"Overview":      requiredText(),
		"NonGoals":      textList(),
		"Cycles":        z.Slice(tddCycleSchema(), z.WithCoercer(strictSlice)).Required(),
		"Risks":         textList(),
		"Architecture":  requiredText(),
	}).Strict()

	strategistSingleSchema = z.Struct(z.Shape{
		"Name":           nameSchema(),
		"Title":          titleSchema(),
		"Desc":           requiredText(),
		"Scope":          enum("single-repo"),
		"PhaseBudget":    positiveInt(),
		"ArtifactBudget": nonNegativeInt(),
		"Prerequisites":  textList(),
		"Rollback":       enum("automatic", "manual", "none"),
		"CurrentState":   requiredText(),
		"TargetState":    requiredText(),
		"NonGoals":       textList(),
		"Steps":          z.Slice(strategistStepSchema(), z.WithCoercer(strictSlice)).Required(),
		"Validation":     textList(),
		"RollbackPlan":   requiredText(),
	}).Strict()

	strategistCrossSchema = z.Struct(z.Shape{
		"Name":              nameSchema(),
		"Title":             titleSchema(),
		"Desc":              requiredText(),
		"Scope":             enum("cross-repo"),
		"PhaseBudget":       positiveInt(),
		"ArtifactBudget":    nonNegativeInt(),
		"Prerequisites":     textList(),
		"Rollback":          enum("automatic", "manual", "none"),
		"CurrentState":      requiredText(),
		"TargetState":       requiredText(),
		"NonGoals":          textList(),
		"Strategy":          requiredText(),
		"Timeline":          z.Slice(timelineEntrySchema(), z.WithCoercer(strictSlice)).Required(),
		"Phases":            z.Slice(strategistPhaseSchema(), z.WithCoercer(strictSlice)).Required(),
		"Cleanup":           cleanupSchema(),
		"ValidationSignoff": textList(),
		"Risks":             z.Slice(strategistRiskSchema(), z.WithCoercer(strictSlice)).Required(),
		"RollbackPlan":      requiredText(),
		"Appendix":          requiredText(),
	}).Strict()
)

// QuickPlan is a lightweight task plan.
type QuickPlan struct {
	Name         string      `json:"name" zog:"name"`
	Title        string      `json:"title" zog:"title"`
	Desc         string      `json:"desc" zog:"desc"`
	Scope        string      `json:"scope" zog:"scope"`
	Goal         string      `json:"goal" zog:"goal"`
	Steps        []QuickStep `json:"steps" zog:"steps"`
	Files        []QuickFile `json:"files" zog:"files"`
	Verification []string    `json:"verification" zog:"verification"`
}

// QuickStep is one ordered action in a quick plan.
type QuickStep struct {
	Action  string   `json:"action" zog:"action"`
	Details []string `json:"details,omitempty" zog:"details"`
}

// QuickFile is one affected file in a quick plan.
type QuickFile struct {
	Path   string `json:"path" zog:"path"`
	Change string `json:"change" zog:"change"`
}

// TDDPlan is an architect plan made of TDD cycles.
type TDDPlan struct {
	Name          string     `json:"name" zog:"name"`
	Title         string     `json:"title" zog:"title"`
	Desc          string     `json:"desc" zog:"desc"`
	CycleBudget   int        `json:"cycle_budget" zog:"cycle_budget"`
	Prerequisites []string   `json:"prerequisites" zog:"prerequisites"`
	Overview      string     `json:"overview" zog:"overview"`
	NonGoals      []string   `json:"non_goals" zog:"non_goals"`
	Cycles        []TDDCycle `json:"cycles" zog:"cycles"`
	Risks         []string   `json:"risks" zog:"risks"`
	Architecture  string     `json:"architecture" zog:"architecture"`
}

// TDDCycle is one cycle in an architect plan.
type TDDCycle struct {
	Title       string        `json:"title" zog:"title"`
	Mode        string        `json:"mode" zog:"mode"`
	Description string        `json:"description" zog:"description"`
	Properties  []TDDProperty `json:"properties" zog:"properties"`
}

// TDDProperty is one property of a TDD cycle.
type TDDProperty struct {
	Description string    `json:"description" zog:"description"`
	Tests       []TDDTest `json:"tests" zog:"tests"`
}

// TDDTest is one assertion attached to a TDD property.
type TDDTest struct {
	File      string `json:"file" zog:"file"`
	Assertion string `json:"assertion" zog:"assertion"`
}

// StrategistSinglePlan is a short-form migration, policy, or config plan.
type StrategistSinglePlan struct {
	Name           string           `json:"name" zog:"name"`
	Title          string           `json:"title" zog:"title"`
	Desc           string           `json:"desc" zog:"desc"`
	Scope          string           `json:"scope" zog:"scope"`
	PhaseBudget    int              `json:"phase_budget" zog:"phase_budget"`
	ArtifactBudget int              `json:"artifact_budget" zog:"artifact_budget"`
	Prerequisites  []string         `json:"prerequisites" zog:"prerequisites"`
	Rollback       string           `json:"rollback" zog:"rollback"`
	CurrentState   string           `json:"current_state" zog:"current_state"`
	TargetState    string           `json:"target_state" zog:"target_state"`
	NonGoals       []string         `json:"non_goals" zog:"non_goals"`
	Steps          []StrategistStep `json:"steps" zog:"steps"`
	Validation     []string         `json:"validation" zog:"validation"`
	RollbackPlan   string           `json:"rollback_plan" zog:"rollback_plan"`
}

// StrategistStep is one step in a short-form strategist plan.
type StrategistStep struct {
	Action    string   `json:"action" zog:"action"`
	Locations []string `json:"locations" zog:"locations"`
	Pattern   string   `json:"pattern,omitempty" zog:"pattern"`
}

// StrategistCrossPlan is a full-form migration, policy, or config plan.
type StrategistCrossPlan struct {
	Name              string               `json:"name" zog:"name"`
	Title             string               `json:"title" zog:"title"`
	Desc              string               `json:"desc" zog:"desc"`
	Scope             string               `json:"scope" zog:"scope"`
	PhaseBudget       int                  `json:"phase_budget" zog:"phase_budget"`
	ArtifactBudget    int                  `json:"artifact_budget" zog:"artifact_budget"`
	Prerequisites     []string             `json:"prerequisites" zog:"prerequisites"`
	Rollback          string               `json:"rollback" zog:"rollback"`
	CurrentState      string               `json:"current_state" zog:"current_state"`
	TargetState       string               `json:"target_state" zog:"target_state"`
	NonGoals          []string             `json:"non_goals" zog:"non_goals"`
	Strategy          string               `json:"strategy" zog:"strategy"`
	Timeline          []StrategistTimeline `json:"timeline" zog:"timeline"`
	Phases            []StrategistPhase    `json:"phases" zog:"phases"`
	Cleanup           StrategistCleanup    `json:"cleanup" zog:"cleanup"`
	ValidationSignoff []string             `json:"validation_signoff" zog:"validation_signoff"`
	Risks             []StrategistRisk     `json:"risks" zog:"risks"`
	RollbackPlan      string               `json:"rollback_plan" zog:"rollback_plan"`
	Appendix          string               `json:"appendix" zog:"appendix"`
}

// StrategistTimeline is one row of the cross-repo timeline table.
type StrategistTimeline struct {
	Phase        string `json:"phase" zog:"phase"`
	Duration     string `json:"duration" zog:"duration"`
	Deadline     string `json:"deadline,omitempty" zog:"deadline"`
	Dependencies string `json:"dependencies,omitempty" zog:"dependencies"`
}

// StrategistPhase is one phase of a cross-repo plan.
type StrategistPhase struct {
	Title       string             `json:"title" zog:"title"`
	Mode        string             `json:"mode" zog:"mode"`
	Description string             `json:"description" zog:"description"`
	Actions     []StrategistAction `json:"actions" zog:"actions"`
	Validation  []string           `json:"validation" zog:"validation"`
	Rollback    []string           `json:"rollback" zog:"rollback"`
}

// StrategistAction is one action in a cross-repo phase.
type StrategistAction struct {
	Action    string   `json:"action" zog:"action"`
	Locations []string `json:"locations" zog:"locations"`
	Pattern   string   `json:"pattern" zog:"pattern"`
}

// StrategistCleanup is the end-state artifact cleanup checklist.
type StrategistCleanup struct {
	Remove []string `json:"remove" zog:"remove"`
	Verify []string `json:"verify" zog:"verify"`
}

// StrategistRisk is one row of the cross-repo risk table.
type StrategistRisk struct {
	Risk       string `json:"risk" zog:"risk"`
	Likelihood string `json:"likelihood" zog:"likelihood"`
	Impact     string `json:"impact" zog:"impact"`
	Mitigation string `json:"mitigation" zog:"mitigation"`
}

// ValidatedPlan is a plan that passed schema validation.
type ValidatedPlan struct {
	Type        string
	Name        string
	Title       string
	Description string
	Data        any
	JSON        []byte
}

// ValidationError reports one or more schema violations.
type ValidationError struct {
	Issues z.ZogIssueList
}

func (e *ValidationError) Error() string {
	parts := make([]string, 0, len(e.Issues))
	for _, issue := range e.Issues {
		where := strings.Join(issue.Path, ".")
		if where == "" {
			parts = append(parts, issue.Message)
		} else {
			parts = append(parts, where+": "+issue.Message)
		}
	}
	return "invalid plan: " + strings.Join(parts, "; ")
}

// Parse validates raw plan JSON for typeName and returns normalized data.
func Parse(typeName string, raw []byte) (ValidatedPlan, error) {
	if !validType(typeName) {
		return ValidatedPlan{}, fmt.Errorf("unknown plan type %q", typeName)
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return ValidatedPlan{}, errors.New("plan must be a JSON object")
	}
	if len(trimmed) > MaxDataBytes {
		return ValidatedPlan{}, fmt.Errorf("plan exceeds %d bytes", MaxDataBytes)
	}
	if !json.Valid(trimmed) {
		return ValidatedPlan{}, errors.New("invalid plan JSON")
	}
	data, issue := zjson.Decode(bytes.NewReader(trimmed))
	if issue != nil {
		if issue.Err != nil {
			return ValidatedPlan{}, fmt.Errorf("invalid plan JSON: %w", issue.Err)
		}
		return ValidatedPlan{}, errors.New("invalid plan JSON")
	}

	var (
		schema z.ComplexZogSchema
		dest   any
	)
	switch typeName {
	case TypeQuick:
		schema, dest = quickSchema, &QuickPlan{}
	case TypeTDD:
		schema, dest = tddSchema, &TDDPlan{}
	default:
		scope, ok := data.Get("scope").(string)
		if !ok {
			return ValidatedPlan{}, &ValidationError{Issues: z.ZogIssueList{{Path: []string{"scope"}, Message: "must be single-repo or cross-repo"}}}
		}
		switch scope {
		case "single-repo":
			schema, dest = strategistSingleSchema, &StrategistSinglePlan{}
		case "cross-repo":
			schema, dest = strategistCrossSchema, &StrategistCrossPlan{}
		default:
			return ValidatedPlan{}, &ValidationError{Issues: z.ZogIssueList{{Path: []string{"scope"}, Message: "must be single-repo or cross-repo"}}}
		}
	}

	if issues := schema.Parse(data, dest); len(issues) > 0 {
		return ValidatedPlan{}, &ValidationError{Issues: issues}
	}
	encoded, err := json.Marshal(dest)
	if err != nil {
		return ValidatedPlan{}, fmt.Errorf("encode plan: %w", err)
	}
	if len(encoded) > MaxDataBytes {
		return ValidatedPlan{}, fmt.Errorf("plan exceeds %d bytes", MaxDataBytes)
	}
	name, title, desc := metaOf(dest)
	return ValidatedPlan{
		Type:        typeName,
		Name:        name,
		Title:       title,
		Description: desc,
		Data:        dest,
		JSON:        encoded,
	}, nil
}

func validType(typeName string) bool {
	for _, candidate := range Types {
		if candidate == typeName {
			return true
		}
	}
	return false
}

// ApplyMergePatch applies an RFC 7396 merge patch to existing plan data.
func ApplyMergePatch(existing, patch []byte) ([]byte, error) {
	var target map[string]any
	if err := json.Unmarshal(existing, &target); err != nil || target == nil {
		return nil, errors.New("stored plan data must be a JSON object")
	}
	trimmed := bytes.TrimSpace(patch)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("changes must be a JSON object")
	}
	var changes map[string]any
	if err := json.Unmarshal(trimmed, &changes); err != nil || changes == nil {
		return nil, errors.New("changes must be a JSON object")
	}
	merged := mergePatch(target, changes)
	encoded, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("encode patched plan: %w", err)
	}
	return encoded, nil
}

func mergePatch(target, patch map[string]any) map[string]any {
	if target == nil {
		target = map[string]any{}
	}
	for key, value := range patch {
		if value == nil {
			delete(target, key)
			continue
		}
		if object, ok := value.(map[string]any); ok {
			existing, _ := target[key].(map[string]any)
			target[key] = mergePatch(existing, object)
			continue
		}
		target[key] = value
	}
	return target
}

func metaOf(data any) (string, string, string) {
	switch plan := data.(type) {
	case *QuickPlan:
		return plan.Name, plan.Title, plan.Desc
	case *TDDPlan:
		return plan.Name, plan.Title, plan.Desc
	case *StrategistSinglePlan:
		return plan.Name, plan.Title, plan.Desc
	case *StrategistCrossPlan:
		return plan.Name, plan.Title, plan.Desc
	default:
		return "", "", ""
	}
}

func quickStepSchema() *z.StructSchema {
	return z.Struct(z.Shape{
		"Action":  requiredText(),
		"Details": optionalTextList(),
	}).Strict()
}

func tddCycleSchema() *z.StructSchema {
	return z.Struct(z.Shape{
		"Title":       requiredText(),
		"Mode":        enum("ephemeral", "durable"),
		"Description": requiredText(),
		"Properties":  z.Slice(tddPropertySchema(), z.WithCoercer(strictSlice)).Required(),
	}).Strict()
}

func tddPropertySchema() *z.StructSchema {
	return z.Struct(z.Shape{
		"Description": requiredText(),
		"Tests": z.Slice(z.Struct(z.Shape{
			"File":      requiredText(),
			"Assertion": requiredText(),
		}).Strict(), z.WithCoercer(strictSlice)).Required(),
	}).Strict()
}

func strategistStepSchema() *z.StructSchema {
	return z.Struct(z.Shape{
		"Action":    requiredText(),
		"Locations": textList(),
		"Pattern":   optionalText(),
	}).Strict()
}

func timelineEntrySchema() *z.StructSchema {
	return z.Struct(z.Shape{
		"Phase":        requiredText(),
		"Duration":     requiredText(),
		"Deadline":     optionalText(),
		"Dependencies": optionalText(),
	}).Strict()
}

func strategistPhaseSchema() *z.StructSchema {
	return z.Struct(z.Shape{
		"Title":       requiredText(),
		"Mode":        enum("ephemeral", "durable"),
		"Description": requiredText(),
		"Actions": z.Slice(z.Struct(z.Shape{
			"Action":    requiredText(),
			"Locations": textList(),
			"Pattern":   requiredText(),
		}).Strict(), z.WithCoercer(strictSlice)).Required(),
		"Validation": textList(),
		"Rollback":   textList(),
	}).Strict()
}

func cleanupSchema() *z.StructSchema {
	return z.Struct(z.Shape{
		"Remove": textList(),
		"Verify": textList(),
	}).Strict()
}

func strategistRiskSchema() *z.StructSchema {
	return z.Struct(z.Shape{
		"Risk":       requiredText(),
		"Likelihood": requiredText(),
		"Impact":     requiredText(),
		"Mitigation": requiredText(),
	}).Strict()
}

func requiredText() *z.StringSchema[string] {
	return z.String(z.WithCoercer(strictString)).Required().TestFunc(func(value *string, _ z.Ctx) bool {
		return strings.TrimSpace(*value) != ""
	}, z.Message("must not be blank"))
}

func optionalText() *z.StringSchema[string] {
	return z.String(z.WithCoercer(strictString)).Optional()
}

func nameSchema() *z.StringSchema[string] {
	return z.String(z.WithCoercer(strictString)).Trim().Required().Min(1).Max(63).Match(slugRE, z.Message("must be a lowercase slug"))
}

func titleSchema() *z.StringSchema[string] {
	return z.String(z.WithCoercer(strictString)).Trim().Required().Min(1).Max(100)
}

func enum(values ...string) *z.StringSchema[string] {
	return z.String(z.WithCoercer(strictString)).Required().OneOf(values)
}

func textList() *z.SliceSchema {
	return z.Slice(requiredText(), z.WithCoercer(strictSlice)).Required()
}

func optionalTextList() *z.SliceSchema {
	return z.Slice(requiredText(), z.WithCoercer(strictSlice)).Optional()
}

func positiveInt() *z.NumberSchema[int] {
	return z.Int(z.WithCoercer(strictInt)).Required().GT(0)
}

func nonNegativeInt() *z.NumberSchema[int] {
	return z.Int(z.WithCoercer(strictInt)).Required().GTE(0)
}

func strictString(data any) (any, error) {
	value, ok := data.(string)
	if !ok {
		return nil, fmt.Errorf("expected string")
	}
	return value, nil
}

func strictInt(data any) (any, error) {
	switch value := data.(type) {
	case float64:
		if math.IsNaN(value) || math.IsInf(value, 0) || math.Trunc(value) != value {
			return nil, fmt.Errorf("expected integer")
		}
		if value < -9007199254740991 || value > 9007199254740991 {
			return nil, fmt.Errorf("integer out of range")
		}
		return int(value), nil
	case int:
		return value, nil
	default:
		return nil, fmt.Errorf("expected integer")
	}
}

func strictSlice(data any) (any, error) {
	value, ok := data.([]any)
	if !ok {
		return nil, fmt.Errorf("expected array")
	}
	return value, nil
}
