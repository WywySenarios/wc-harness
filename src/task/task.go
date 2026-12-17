// Package task provides the harness-native task tool that runs one subagent
// turn in a child session and returns its final answer.
package task

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/WywySenarios/wc-harness/src/agent"
	"github.com/WywySenarios/wc-harness/src/store"
	"github.com/WywySenarios/wc-harness/src/tools"
)

// Name is the tool name advertised to the model.
const Name = "task"

const (
	maxPromptBytes = 64 << 10
	maxAgentBytes  = 63
)

var parameters = json.RawMessage(`{
  "type": "object",
  "properties": {
    "subagent_type": {
      "type": "string",
      "description": "Agent roster name to run as a subagent."
    },
    "prompt": {
      "type": "string",
      "description": "Full standalone instructions for the subagent."
    }
  },
  "required": ["subagent_type", "prompt"],
  "additionalProperties": false
}`)

// Config wires the task tool to one parent session.
type Config struct {
	ParentSessionID string
	AgentsDir       string
	Store           *store.Store
	CallEventID     func(callID string) (int64, bool)
}

type arguments struct {
	SubagentType string `json:"subagent_type"`
	Prompt       string `json:"prompt"`
}

// Tool returns the task tool bound to cfg's parent session.
func Tool(cfg Config) tools.Tool {
	return tools.Tool{
		Name:        Name,
		Description: "Delegate a self-contained task to a subagent. The subagent runs in its own conversation and returns its final answer.",
		Parameters:  parameters,
		Exec:        cfg.exec,
	}
}

func (c Config) exec(ctx context.Context, _ string, argsJSON string) (result tools.Result, err error) {
	started := time.Now()
	result = tools.Result{StartedAt: started}
	defer func() { result.Duration = time.Since(started) }()

	var args arguments
	decoder := json.NewDecoder(strings.NewReader(argsJSON))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&args); err != nil {
		return failure(result, fmt.Errorf("invalid task arguments: %w", err)), nil
	}
	args.SubagentType = strings.TrimSpace(args.SubagentType)
	if args.SubagentType == "" {
		return failure(result, errors.New("subagent_type is required")), nil
	}
	if len(args.SubagentType) > maxAgentBytes {
		return failure(result, fmt.Errorf("subagent_type is longer than %d bytes", maxAgentBytes)), nil
	}
	if strings.TrimSpace(args.Prompt) == "" {
		return failure(result, errors.New("prompt is required")), nil
	}
	if len(args.Prompt) > maxPromptBytes {
		return failure(result, fmt.Errorf("prompt is longer than %d bytes", maxPromptBytes)), nil
	}

	source, err := c.Store.SessionSource(ctx, c.ParentSessionID)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return failure(result, fmt.Errorf("read session source: %w", err)), nil
	}
	if source != "manual" {
		return failure(result, store.ErrSubagentNesting), nil
	}
	if err := agent.CheckSubagent(c.AgentsDir, args.SubagentType); err != nil {
		return failure(result, err), nil
	}

	callID := tools.CallIDFromContext(ctx)
	callEventID, ok := c.CallEventID(callID)
	if !ok {
		return failure(result, fmt.Errorf("tool call %q has no persisted event", callID)), nil
	}
	project, err := c.Store.SessionProject(ctx, c.ParentSessionID)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return failure(result, fmt.Errorf("read session project: %w", err)), nil
	}

	childID, err := c.Store.CreateSubagent(ctx, c.ParentSessionID, callEventID, args.SubagentType, args.Prompt, project)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return failure(result, fmt.Errorf("start subagent: %w", err)), nil
	}

	status, err := c.Store.WaitSessionDone(ctx, childID)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return failure(result, fmt.Errorf("wait for subagent: %w", err)), nil
	}
	outcome, err := c.Store.SubagentResult(ctx, childID)
	if err != nil {
		if ctx.Err() != nil {
			return result, ctx.Err()
		}
		return failure(result, fmt.Errorf("read subagent result: %w", err)), nil
	}

	if status == "idle" && outcome.Reason == "answer" {
		result.ExitCode = 0
		result.Stdout = fmt.Sprintf("subagent session: %s\n\n%s", childID, outcome.Message)
		return result, nil
	}
	detail := outcome.Error
	if detail == "" {
		detail = outcome.Message
	}
	reason := outcome.Reason
	if reason == "" {
		reason = status
	}
	result.ExitCode = 1
	result.Stderr = fmt.Sprintf("subagent session: %s\nreason: %s\n%s", childID, reason, detail)
	return result, nil
}

func failure(result tools.Result, err error) tools.Result {
	result.ExitCode = 1
	result.Stderr = "error: " + err.Error()
	return result
}
