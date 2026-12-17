package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/WywySenarios/wc-harness/src/store"
	"github.com/WywySenarios/wc-harness/src/tools"
)

// Tool names advertised to the model.
const (
	CreateToolName = "create-plan"
	EditToolName   = "edit-plan"
	ReadToolName   = "read-plan"
	ListToolName   = "list-plan"
)

const createParameters = `{
  "type": "object",
  "properties": {
    "type": {
      "type": "string",
      "enum": ["quick", "tdd", "migration", "policy", "config"],
      "description": "Plan shape to validate and render."
    },
    "plan": {
      "type": "object",
      "description": "Structured plan JSON. Common fields: name (lowercase slug), title (max 100 chars), desc. quick: scope, goal, steps[{action, details[]}], files[{path, change}], verification[]. tdd: cycle_budget (>0), prerequisites[], overview, non_goals[], cycles[{title, mode: ephemeral|durable, description, properties[{description, tests[{file, assertion}]}]}], risks[], architecture. migration|policy|config: scope single-repo|cross-repo, phase_budget (>0), artifact_budget (>=0), prerequisites[], rollback automatic|manual|none, current_state, target_state, non_goals[]; single-repo adds steps[{action, locations[], pattern?}], validation[], rollback_plan; cross-repo adds strategy, timeline[{phase, duration, deadline?, dependencies?}], phases[{title, mode, description, actions[{action, locations[], pattern}], validation[], rollback[]}], cleanup{remove[], verify[]}, validation_signoff[], risks[{risk, likelihood, impact, mitigation}], rollback_plan, appendix."
    }
  },
  "required": ["type", "plan"],
  "additionalProperties": false
}`

const editParameters = `{
  "type": "object",
  "properties": {
    "plan_id": {
      "type": "integer",
      "minimum": 1,
      "description": "Plan id from read-plan."
    },
    "changes": {
      "type": "object",
      "description": "RFC 7396 JSON Merge Patch applied to the stored plan data; arrays replace wholesale."
    }
  },
  "required": ["plan_id", "changes"],
  "additionalProperties": false
}`

const readParameters = `{
  "type": "object",
  "properties": {
    "plan_id": {
      "type": "integer",
      "minimum": 1,
      "description": "Plan id to render as Markdown."
    }
  },
  "required": ["plan_id"],
  "additionalProperties": false
}`

const listParameters = `{
  "type": "object",
  "properties": {},
  "additionalProperties": false
}`

// Config binds the plan tools to one running session.
type Config struct {
	SessionID string
	Store     *store.Store
}

type createArguments struct {
	Type string          `json:"type"`
	Plan json.RawMessage `json:"plan"`
}

type editArguments struct {
	PlanID  int64           `json:"plan_id"`
	Changes json.RawMessage `json:"changes"`
}

type readArguments struct {
	PlanID int64 `json:"plan_id"`
}

// Tools returns the create, edit, read, and list plan tools for cfg's session.
func Tools(cfg Config) []tools.Tool {
	return []tools.Tool{
		{
			Name:        CreateToolName,
			Description: "Create a structured plan owned by this session from JSON. The server validates the plan and renders Markdown from fixed templates on read.",
			Parameters:  json.RawMessage(createParameters),
			Exec:        cfg.create,
		},
		{
			Name:        EditToolName,
			Description: "Edit one of this session's plans with an RFC 7396 JSON Merge Patch. Arrays replace wholesale and the merged result is validated against the plan type. Reminder: parent plans are read-only.",
			Parameters:  json.RawMessage(editParameters),
			Exec:        cfg.edit,
		},
		{
			Name:        ReadToolName,
			Description: "Read a visible plan as rendered Markdown by plan id.",
			Parameters:  json.RawMessage(readParameters),
			Exec:        cfg.read,
		},
		{
			Name:        ListToolName,
			Description: "List this session's plans and its direct parent's plans as Markdown.",
			Parameters:  json.RawMessage(listParameters),
			Exec:        cfg.list,
		},
	}
}

func (c Config) create(ctx context.Context, _ string, argsJSON string) (result tools.Result, err error) {
	started := time.Now()
	result = tools.Result{StartedAt: started}
	defer func() { result.Duration = time.Since(started) }()

	var args createArguments
	if err := decodeArguments(argsJSON, &args); err != nil {
		return failure(result, fmt.Errorf("invalid create-plan arguments: %w", err)), nil
	}
	validated, err := Parse(args.Type, args.Plan)
	if err != nil {
		return failure(result, err), nil
	}
	summary, renamed, err := c.Store.CreatePlan(ctx, c.SessionID, store.PlanCreate{
		Type:        validated.Type,
		Name:        validated.Name,
		Title:       validated.Title,
		Description: validated.Description,
		Data:        validated.JSON,
	})
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return failure(result, err), nil
	}
	payload, err := json.Marshal(struct {
		ID             int64 `json:"id"`
		Revision       int64 `json:"revision"`
		SessionRenamed bool  `json:"session_renamed"`
	}{ID: summary.ID, Revision: summary.Revision, SessionRenamed: renamed})
	if err != nil {
		return failure(result, fmt.Errorf("encode create-plan result: %w", err)), nil
	}
	result.Stdout = string(payload) + "\n"
	return result, nil
}

func (c Config) edit(ctx context.Context, _ string, argsJSON string) (result tools.Result, err error) {
	started := time.Now()
	result = tools.Result{StartedAt: started}
	defer func() { result.Duration = time.Since(started) }()

	var args editArguments
	if err := decodeArguments(argsJSON, &args); err != nil {
		return failure(result, fmt.Errorf("invalid edit-plan arguments: %w", err)), nil
	}
	if args.PlanID <= 0 {
		return failure(result, errors.New("plan_id must be positive")), nil
	}
	if patchHasType(args.Changes) {
		return failure(result, errors.New("plan type is immutable; changes apply to plan data only")), nil
	}

	record, err := c.Store.ReadPlan(ctx, c.SessionID, args.PlanID)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return failure(result, err), nil
	}
	if record.Inherited {
		return failure(result, store.ErrPlanReadOnly), nil
	}
	merged, err := ApplyMergePatch(record.Data, args.Changes)
	if err != nil {
		return failure(result, err), nil
	}
	validated, err := Parse(record.Type, merged)
	if err != nil {
		return failure(result, err), nil
	}
	summary, err := c.Store.UpdatePlan(ctx, c.SessionID, args.PlanID, record.Revision, store.PlanUpdate{
		Name:        validated.Name,
		Title:       validated.Title,
		Description: validated.Description,
		Data:        validated.JSON,
	})
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return failure(result, err), nil
	}
	payload, err := json.Marshal(struct {
		ID       int64 `json:"id"`
		Revision int64 `json:"revision"`
	}{ID: summary.ID, Revision: summary.Revision})
	if err != nil {
		return failure(result, fmt.Errorf("encode edit-plan result: %w", err)), nil
	}
	result.Stdout = string(payload) + "\n"
	return result, nil
}

func (c Config) read(ctx context.Context, _ string, argsJSON string) (result tools.Result, err error) {
	started := time.Now()
	result = tools.Result{StartedAt: started}
	defer func() { result.Duration = time.Since(started) }()

	var args readArguments
	if err := decodeArguments(argsJSON, &args); err != nil {
		return failure(result, fmt.Errorf("invalid read-plan arguments: %w", err)), nil
	}
	if args.PlanID <= 0 {
		return failure(result, errors.New("plan_id must be positive")), nil
	}
	record, err := c.Store.ReadPlan(ctx, c.SessionID, args.PlanID)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return failure(result, err), nil
	}
	validated, err := Parse(record.Type, record.Data)
	if err != nil {
		return failure(result, fmt.Errorf("stored plan is invalid: %w", err)), nil
	}
	markdown, err := Render(record.Type, validated.Data, record.CreatedAt, record.UpdatedAt)
	if err != nil {
		return failure(result, err), nil
	}
	result.Stdout = markdown
	return result, nil
}

func (c Config) list(ctx context.Context, _ string, argsJSON string) (result tools.Result, err error) {
	started := time.Now()
	result = tools.Result{StartedAt: started}
	defer func() { result.Duration = time.Since(started) }()

	var args struct{}
	if err := decodeArguments(argsJSON, &args); err != nil {
		return failure(result, fmt.Errorf("invalid list-plan arguments: %w", err)), nil
	}
	plans, err := c.Store.ListPlans(ctx, c.SessionID)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return failure(result, err), nil
	}
	result.Stdout = renderPlanList(plans)
	return result, nil
}

func decodeArguments(raw string, dest any) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON")
		}
		return err
	}
	return nil
}

func patchHasType(raw []byte) bool {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		return false
	}
	_, ok := object["type"]
	return ok
}

func renderPlanList(plans []store.PlanSummary) string {
	if len(plans) == 0 {
		return "No plans.\n"
	}
	var out strings.Builder
	out.WriteString("# Plans\n\n")
	for _, item := range plans {
		fmt.Fprintf(&out, "- #%d — %s (`%s`, updated %s)", item.ID, singleLine(item.Title), item.Type, item.UpdatedAt.UTC().Format(time.RFC3339))
		if item.Inherited {
			out.WriteString(" — inherited from parent (read-only)")
		}
		fmt.Fprintf(&out, ": %s\n", singleLine(item.Description))
	}
	return out.String()
}

func singleLine(value string) string {
	value = strings.ReplaceAll(value, "\r\n", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	return strings.ReplaceAll(value, "\r", " ")
}

func failure(result tools.Result, err error) tools.Result {
	result.ExitCode = 1
	result.Stderr = "error: " + err.Error()
	return result
}
