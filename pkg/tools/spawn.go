package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
)

// maxSpawnTimeoutMinutes is the upper bound of the optional per-spawn
// timeout_minutes argument.
//
// The ceiling matches the highest standard cooldown tier that is still
// waitable (25 minutes) plus headroom, and it stays within the plan's
// locked constraint that the default sub-turn timeout must not be raised
// above 30 minutes.
const maxSpawnTimeoutMinutes = 30

type SpawnTool struct {
	spawner        SubTurnSpawner
	defaultModel   string
	maxTokens      int
	temperature    float64
	allowlistCheck func(targetAgentID string) bool
}

// Compile-time check: SpawnTool implements AsyncExecutor.
var _ AsyncExecutor = (*SpawnTool)(nil)

func NewSpawnTool(manager *SubagentManager) *SpawnTool {
	if manager == nil {
		return &SpawnTool{}
	}
	return &SpawnTool{
		defaultModel: manager.defaultModel,
		maxTokens:    manager.maxTokens,
		temperature:  manager.temperature,
	}
}

// SetSpawner sets the SubTurnSpawner for direct sub-turn execution.
func (t *SpawnTool) SetSpawner(spawner SubTurnSpawner) {
	t.spawner = spawner
}

func (t *SpawnTool) Name() string {
	return "spawn"
}

func (t *SpawnTool) Description() string {
	return "Spawn a subagent to handle a task in the background. Use this for complex or time-consuming tasks that can run independently. The subagent will complete the task and report back when done."
}

func (t *SpawnTool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"task": map[string]any{
				"type":        "string",
				"description": "The task for subagent to complete",
			},
			"label": map[string]any{
				"type":        "string",
				"description": "Optional short label for the task (for display)",
			},
			"agent_id": map[string]any{
				"type":        "string",
				"description": "Optional target agent ID to delegate the task to",
			},
			"timeout_minutes": map[string]any{
				"type":        "integer",
				"description": "Optional hard timeout for this subagent, in minutes (1-30). Use a value SHORTER than the configured default to force early completion. Omit to use the configured default (agents.defaults.subturn.default_timeout_minutes).",
				"minimum":     1,
				"maximum":     30,
			},
		},
		"required": []string{"task"},
	}
}

func (t *SpawnTool) SetAllowlistChecker(check func(targetAgentID string) bool) {
	t.allowlistCheck = check
}

func (t *SpawnTool) Execute(ctx context.Context, args map[string]any) *ToolResult {
	return t.execute(ctx, args, nil)
}

// ExecuteAsync implements AsyncExecutor. The callback is passed through to the
// subagent manager as a call parameter — never stored on the SpawnTool instance.
func (t *SpawnTool) ExecuteAsync(
	ctx context.Context,
	args map[string]any,
	cb AsyncCallback,
) *ToolResult {
	return t.execute(ctx, args, cb)
}

func (t *SpawnTool) execute(
	ctx context.Context,
	args map[string]any,
	cb AsyncCallback,
) *ToolResult {
	task, ok := args["task"].(string)
	if !ok || strings.TrimSpace(task) == "" {
		return ErrorResult("task is required and must be a non-empty string")
	}

	label, ok := args["label"].(string)
	if !ok {
		label = ""
	}
	agentID, ok := args["agent_id"].(string)
	if !ok {
		agentID = ""
	}
	targetAgentID := strings.TrimSpace(agentID)

	// Parse the optional per-spawn timeout.
	//
	// 0 means "use the configured default" (agents.defaults.subturn.default_timeout_minutes,
	// resolved at spawn time by the agent layer), so the argument is only
	// applied when it is present AND valid.
	timeoutMinutes := 0
	if raw, present := args["timeout_minutes"]; present {
		switch v := raw.(type) {
		case float64:
			if v != math.Trunc(v) {
				return ErrorResult("timeout_minutes must be an integer number of minutes")
			}
			timeoutMinutes = int(v)
		case int:
			timeoutMinutes = v
		case int64:
			timeoutMinutes = int(v)
		case json.Number:
			n, err := v.Int64()
			if err != nil {
				return ErrorResult(fmt.Sprintf("timeout_minutes must be an integer number of minutes, got %q", v.String()))
			}
			timeoutMinutes = int(n)
		default:
			return ErrorResult(fmt.Sprintf("timeout_minutes must be an integer number of minutes, got %T", raw))
		}
		if timeoutMinutes < 1 || timeoutMinutes > maxSpawnTimeoutMinutes {
			return ErrorResult(fmt.Sprintf("timeout_minutes must be between 1 and %d, got %d", maxSpawnTimeoutMinutes, timeoutMinutes))
		}
	}

	// Check allowlist if targeting a specific agent
	if targetAgentID != "" && t.allowlistCheck != nil {
		if !t.allowlistCheck(targetAgentID) {
			return ErrorResult(fmt.Sprintf("not allowed to spawn agent '%s'", targetAgentID))
		}
	}

	// Build system prompt for spawned subagent
	systemPrompt := fmt.Sprintf(
		`You are a spawned subagent running in the background. Complete the given task independently and report back when done.

Task: %s`,
		task,
	)

	if label != "" {
		systemPrompt = fmt.Sprintf(
			`You are a spawned subagent labeled "%s" running in the background. Complete the given task independently and report back when done.

Task: %s`,
			label,
			task,
		)
	}

	// Use spawner if available (direct SpawnSubTurn call)
	if t.spawner != nil {
		// Launch async sub-turn in goroutine
		go func() {
			result, err := t.spawner.SpawnSubTurn(ctx, SubTurnConfig{
				Model:         t.defaultModel,
				Tools:         nil, // Will inherit from parent via context
				SystemPrompt:  systemPrompt,
				MaxTokens:     t.maxTokens,
				Temperature:   t.temperature,
				Async:         true, // Async execution
				Critical:      true, // Background spawn should survive parent turn completion
				TargetAgentID: targetAgentID,
				// 0 means "use the configured default", which the agent layer
				// resolves from agents.defaults.subturn.default_timeout_minutes.
				Timeout: time.Duration(timeoutMinutes) * time.Minute,
			})
			if err != nil {
				result = ErrorResult(fmt.Sprintf("Spawn failed: %v", err)).WithError(err)
			}

			// Call callback if provided
			if cb != nil {
				cb(ctx, result)
			}
		}()

		// Return immediate acknowledgment
		if label != "" {
			return AsyncResult(fmt.Sprintf("Spawned subagent '%s' for task: %s", label, task))
		}
		return AsyncResult(fmt.Sprintf("Spawned subagent for task: %s", task))
	}

	// Fallback: spawner not configured
	return ErrorResult("Subagent manager not configured")
}
