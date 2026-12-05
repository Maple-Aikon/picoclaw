package tools

import (
	"context"
	"strings"
	"testing"
	"time"
)

// mockSpawner implements SubTurnSpawner for testing.
type mockSpawner struct {
	lastConfig SubTurnConfig
	done       chan struct{}
}

func (m *mockSpawner) SpawnSubTurn(ctx context.Context, cfg SubTurnConfig) (*ToolResult, error) {
	m.lastConfig = cfg
	if m.done != nil {
		close(m.done)
	}

	// Extract task from system prompt for response
	task := cfg.SystemPrompt
	if strings.Contains(task, "Task: ") {
		parts := strings.Split(task, "Task: ")
		if len(parts) > 1 {
			task = parts[1]
		}
	}
	return &ToolResult{
		ForLLM:  "Task completed: " + task,
		ForUser: "Task completed",
	}, nil
}

func TestSpawnTool_Execute_EmptyTask(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSpawnTool(manager)

	ctx := context.Background()

	tests := []struct {
		name string
		args map[string]any
	}{
		{"empty string", map[string]any{"task": ""}},
		{"whitespace only", map[string]any{"task": "   "}},
		{"tabs and newlines", map[string]any{"task": "\t\n  "}},
		{"missing task key", map[string]any{"label": "test"}},
		{"wrong type", map[string]any{"task": 123}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tool.Execute(ctx, tt.args)
			if result == nil {
				t.Fatal("Result should not be nil")
			}
			if !result.IsError {
				t.Error("Expected error for invalid task parameter")
			}
			if !strings.Contains(result.ForLLM, "task is required") {
				t.Errorf("Error message should mention 'task is required', got: %s", result.ForLLM)
			}
		})
	}
}

func TestSpawnTool_Execute_ValidTask(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSpawnTool(manager)
	spawner := &mockSpawner{done: make(chan struct{})}
	tool.SetSpawner(spawner)

	ctx := context.Background()
	args := map[string]any{
		"task":     "Write a haiku about coding",
		"label":    "haiku-task",
		"agent_id": "research",
	}

	result := tool.Execute(ctx, args)
	if result == nil {
		t.Fatal("Result should not be nil")
	}
	if result.IsError {
		t.Errorf("Expected success for valid task, got error: %s", result.ForLLM)
	}
	if !result.Async {
		t.Error("SpawnTool should return async result")
	}
	<-spawner.done
	if spawner.lastConfig.TargetAgentID != "research" {
		t.Errorf("TargetAgentID = %q, want research", spawner.lastConfig.TargetAgentID)
	}
	if !spawner.lastConfig.Critical {
		t.Error("SpawnTool should mark background subturns as critical")
	}
}

func TestSpawnTool_Execute_NilManager(t *testing.T) {
	tool := NewSpawnTool(nil)

	ctx := context.Background()
	args := map[string]any{"task": "test task"}

	result := tool.Execute(ctx, args)
	if !result.IsError {
		t.Error("Expected error for nil manager")
	}
	if !strings.Contains(result.ForLLM, "Subagent manager not configured") {
		t.Errorf("Error message should mention manager not configured, got: %s", result.ForLLM)
	}
}

// TestSpawnTool_TimeoutMinutes_Forwarded verifies that timeout_minutes is
// forwarded to the sub-turn configuration as a duration.
func TestSpawnTool_TimeoutMinutes_Forwarded(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSpawnTool(manager)
	spawner := &mockSpawner{done: make(chan struct{})}
	tool.SetSpawner(spawner)

	result := tool.Execute(context.Background(), map[string]any{
		"task":            "short task",
		"timeout_minutes": 5,
	})
	if result == nil {
		t.Fatal("Result should not be nil")
	}
	if result.IsError {
		t.Fatalf("unexpected error: %s", result.ForLLM)
	}
	<-spawner.done
	if spawner.lastConfig.Timeout != 5*time.Minute {
		t.Errorf("Timeout = %v, want 5m", spawner.lastConfig.Timeout)
	}
}

// TestSpawnTool_TimeoutMinutes_AbsentKeepsDefault verifies that omitting
// timeout_minutes leaves Timeout at 0, which means "use the configured
// default" (resolved by the agent layer at spawn time).
func TestSpawnTool_TimeoutMinutes_AbsentKeepsDefault(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")
	tool := NewSpawnTool(manager)
	spawner := &mockSpawner{done: make(chan struct{})}
	tool.SetSpawner(spawner)

	tool.Execute(context.Background(), map[string]any{"task": "no timeout"})
	<-spawner.done
	if spawner.lastConfig.Timeout != 0 {
		t.Errorf("Timeout = %v, want 0 (meaning: use configured default)", spawner.lastConfig.Timeout)
	}
}

// TestSpawnTool_TimeoutMinutes_InvalidRejected verifies that out-of-range
// and non-integer values are rejected before any sub-turn is spawned.
func TestSpawnTool_TimeoutMinutes_InvalidRejected(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")

	for _, tc := range []struct {
		name  string
		value any
	}{
		{"zero", 0},
		{"negative", -1},
		{"above maximum", maxSpawnTimeoutMinutes + 1},
		{"fractional", 5.5},
		{"string", "5"},
		{"bool", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := NewSpawnTool(manager)
			spawner := &mockSpawner{done: make(chan struct{})}
			tool.SetSpawner(spawner)

			result := tool.Execute(context.Background(), map[string]any{
				"task":            "bad timeout",
				"timeout_minutes": tc.value,
			})
			if result == nil {
				t.Fatal("Result should not be nil")
			}
			if !result.IsError {
				t.Errorf("expected an error for timeout_minutes = %v", tc.value)
			}
			// The invalid argument must be rejected BEFORE the spawn, so no
			// sub-turn may have been started.
			select {
			case <-spawner.done:
				t.Error("no sub-turn may be spawned when timeout_minutes is invalid")
			default:
			}
		})
	}
}

// TestSpawnTool_TimeoutMinutes_IntegerTypesAccepted verifies that the
// integer spellings a provider may emit are all accepted.
func TestSpawnTool_TimeoutMinutes_IntegerTypesAccepted(t *testing.T) {
	provider := &MockLLMProvider{}
	manager := NewSubagentManager(provider, "test-model", "/tmp/test")

	for _, tc := range []struct {
		name  string
		value any
	}{
		{"float64", float64(7)},
		{"int", 7},
		{"int64", int64(7)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := NewSpawnTool(manager)
			spawner := &mockSpawner{done: make(chan struct{})}
			tool.SetSpawner(spawner)

			result := tool.Execute(context.Background(), map[string]any{
				"task":            "typed timeout",
				"timeout_minutes": tc.value,
			})
			if result.IsError {
				t.Fatalf("unexpected error: %s", result.ForLLM)
			}
			<-spawner.done
			if spawner.lastConfig.Timeout != 7*time.Minute {
				t.Errorf("Timeout = %v, want 7m", spawner.lastConfig.Timeout)
			}
		})
	}
}

// TestSpawnTool_Parameters_ExposeTimeoutMinutes verifies the schema
// advertises the argument, so the model can actually pass it.
func TestSpawnTool_Parameters_ExposeTimeoutMinutes(t *testing.T) {
	tool := NewSpawnTool(nil)

	params := tool.Parameters()
	props, ok := params["properties"].(map[string]any)
	if !ok {
		t.Fatalf("parameters have no properties map: %T", params["properties"])
	}
	prop, ok := props["timeout_minutes"].(map[string]any)
	if !ok {
		t.Fatal("parameters must expose timeout_minutes")
	}
	if prop["type"] != "integer" {
		t.Errorf("timeout_minutes type = %v, want integer", prop["type"])
	}
	if prop["minimum"] != 1 {
		t.Errorf("timeout_minutes minimum = %v, want 1", prop["minimum"])
	}
	if prop["maximum"] != maxSpawnTimeoutMinutes {
		t.Errorf("timeout_minutes maximum = %v, want %d", prop["maximum"], maxSpawnTimeoutMinutes)
	}
}
