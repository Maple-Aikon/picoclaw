package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sipeed/picoclaw/pkg/config"
)

// PR2 — the `intent` tool-call argument.
//
// These tests encode the acceptance criteria from the async adversarial
// review (tmp/doubt-review-pr1-pr2-pr3-20261202.md, F2.11) plus the
// lifecycle exemption that keeps PR3 reachable (F2.2).
//
// The rollout is per provider family and OFF by default. Nothing here may
// change the behaviour of a system that never opted in.

// --- helpers ---

type intentProbeTool struct {
	name       string
	params     map[string]any
	lastArgs   map[string]any
	executeErr error
}

func (t *intentProbeTool) Name() string               { return t.name }
func (t *intentProbeTool) Description() string        { return "probe" }
func (t *intentProbeTool) Parameters() map[string]any { return t.params }

func (t *intentProbeTool) Execute(_ context.Context, args map[string]any) *ToolResult {
	t.lastArgs = args
	if t.executeErr != nil {
		return ErrorResult(t.executeErr.Error()).WithErrorKind(ErrInvalidInput)
	}
	return NewToolResult("ok")
}

func newIntentProbe(name string) *intentProbeTool {
	return &intentProbeTool{
		name: name,
		params: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"path": map[string]any{"type": "string"},
			},
		},
	}
}

func intentRegistryWith(t *testing.T, policy IntentPolicy, toolsToRegister ...Tool) *ToolRegistry {
	t.Helper()
	reg := NewToolRegistry()
	reg.SetIntentPolicy(policy)
	for _, tool := range toolsToRegister {
		reg.Register(tool)
	}
	return reg
}

// --- F2.5 / rollout resolution ---

func TestResolveIntentPolicyIsOffByDefault(t *testing.T) {
	policy := ResolveIntentPolicy(nil, []string{"minimax-anthropic"})
	if policy.Enabled() {
		t.Fatalf("nil config must leave the feature off, got mode %v", policy.Mode)
	}
	if policy.Required() {
		t.Fatal("nil config must not require intent")
	}
}

func TestResolveIntentPolicyPerFamily(t *testing.T) {
	tests := []struct {
		name     string
		cfg      *config.ToolIntentConfig
		families []string
		wantMode IntentMode
	}{
		{
			name:     "unlisted family stays off",
			cfg:      &config.ToolIntentConfig{Require: []string{"minimax-anthropic"}},
			families: []string{"anthropic"},
			wantMode: IntentModeOff,
		},
		{
			name:     "observe stage for a listed family",
			cfg:      &config.ToolIntentConfig{Observe: []string{"minimax-anthropic"}},
			families: []string{"minimax-anthropic"},
			wantMode: IntentModeObserve,
		},
		{
			name:     "require stage for a listed family",
			cfg:      &config.ToolIntentConfig{Require: []string{"minimax-anthropic"}},
			families: []string{"minimax-anthropic"},
			wantMode: IntentModeRequire,
		},
		{
			name:     "require is NOT selected when a fallback family is unproven",
			cfg:      &config.ToolIntentConfig{Require: []string{"minimax-anthropic"}},
			families: []string{"minimax-anthropic", "anthropic"},
			wantMode: IntentModeObserve,
		},
		{
			name: "require is selected when every candidate family is proven",
			cfg: &config.ToolIntentConfig{
				Require: []string{"minimax-anthropic", "anthropic"},
			},
			families: []string{"minimax-anthropic", "anthropic"},
			wantMode: IntentModeRequire,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ResolveIntentPolicy(tc.cfg, tc.families)
			if got.Mode != tc.wantMode {
				t.Fatalf("mode = %v, want %v", got.Mode, tc.wantMode)
			}
		})
	}
}

// --- F2.11(1) projection: intent advertised, lifecycle exempt ---

func TestToProviderDefsAdvertisesIntentOnlyForNonLifecycleTools(t *testing.T) {
	probe := newIntentProbe("probe_tool")
	lifecycle := newIntentProbe("goal_progress")
	reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeRequire, MaxLength: DefaultIntentMaxLength}, probe, lifecycle)

	defs := reg.ToProviderDefs()
	byName := map[string]map[string]any{}
	for _, def := range defs {
		byName[def.Function.Name] = def.Function.Parameters
	}

	probeParams, ok := byName["probe_tool"]
	if !ok {
		t.Fatal("probe_tool missing from projection")
	}
	props, _ := probeParams["properties"].(map[string]any)
	if _, ok := props[IntentFieldName]; !ok {
		t.Fatal("probe_tool projection must advertise intent")
	}
	required, _ := probeParams["required"].([]string)
	found := false
	for _, field := range required {
		if field == IntentFieldName {
			found = true
		}
	}
	if !found {
		t.Fatalf("probe_tool projection must mark intent required, got %v", required)
	}

	// F2.2 — the lifecycle tools keep their schema byte-identical.
	lifeParams, ok := byName["goal_progress"]
	if !ok {
		t.Fatal("goal_progress missing from projection")
	}
	lifeProps, _ := lifeParams["properties"].(map[string]any)
	if _, ok := lifeProps[IntentFieldName]; ok {
		t.Fatal("goal_progress must NOT advertise intent (F2.2)")
	}
}

// --- F2.1 — the tool's own schema is never mutated ---

func TestToProviderDefsDoesNotMutateToolParameters(t *testing.T) {
	probe := newIntentProbe("probe_tool")
	reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeRequire, MaxLength: DefaultIntentMaxLength}, probe)

	before, err := json.Marshal(probe.params)
	if err != nil {
		t.Fatalf("marshal before: %v", err)
	}

	_ = reg.ToProviderDefs()

	after, err := json.Marshal(probe.params)
	if err != nil {
		t.Fatalf("marshal after: %v", err)
	}
	if string(before) != string(after) {
		t.Fatalf("tool Parameters() was mutated by the projection: before=%s after=%s", before, after)
	}
}

// --- F2.8 — the second schema emission path agrees ---

func TestGetDefinitionsAdvertisesIntentToo(t *testing.T) {
	probe := newIntentProbe("probe_tool")
	reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeRequire, MaxLength: DefaultIntentMaxLength}, probe)

	defs := reg.GetDefinitions()
	for _, def := range defs {
		fn, _ := def["function"].(map[string]any)
		params, _ := fn["parameters"].(map[string]any)
		props, _ := params["properties"].(map[string]any)
		if _, ok := props[IntentFieldName]; !ok {
			t.Fatalf("GetDefinitions must advertise intent for %v", fn["name"])
		}
	}
}

// --- F2.3 — an MCP tool that owns `intent` is untouched ---

func TestToolThatDeclaresItsOwnIntentIsUnaffected(t *testing.T) {
	mcpTool := &intentProbeTool{
		name: "mcp_probe",
		params: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"intent": map[string]any{"type": "string", "description": "server's own arg"},
			},
			"required": []string{"intent"},
		},
	}
	reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeRequire, MaxLength: DefaultIntentMaxLength}, mcpTool)

	// The projection must NOT overwrite the server's own property.
	for _, def := range reg.ToProviderDefs() {
		if def.Function.Name != "mcp_probe" {
			continue
		}
		props, _ := def.Function.Parameters["properties"].(map[string]any)
		prop, _ := props[IntentFieldName].(map[string]any)
		if desc, _ := prop["description"].(string); desc != "server's own arg" {
			t.Fatalf("server's own intent definition was overwritten: %v", prop)
		}
	}

	// And the value must reach the tool unstripped.
	result := reg.ExecuteWithContext(context.Background(), "mcp_probe",
		map[string]any{"intent": "server meaning"}, "", "", nil)
	if result.IsError {
		t.Fatalf("MCP tool must not be rejected: %s", result.ForLLM)
	}
	if _, present := mcpTool.lastArgs["intent"]; !present {
		t.Fatal("the server's own intent argument must reach the tool")
	}
}

// --- F2.11(4) — require stage rejects a missing intent ---

func TestRequireStageRejectsMissingIntent(t *testing.T) {
	probe := newIntentProbe("probe_tool")
	reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeRequire, MaxLength: DefaultIntentMaxLength}, probe)

	result := reg.ExecuteWithContext(context.Background(), "probe_tool",
		map[string]any{"path": "/tmp/x"}, "", "", nil)
	if !result.IsError {
		t.Fatal("a call without intent must be rejected in the require stage")
	}
	if result.ErrKind != ErrInvalidInput {
		t.Fatalf("ErrKind = %v, want ErrInvalidInput", result.ErrKind)
	}
	if !strings.Contains(result.ForLLM, IntentFieldName) {
		t.Fatalf("the error must name the field, got %q", result.ForLLM)
	}
}

// --- F2.11(3) — intent is stripped before execution ---

func TestIntentIsStrippedBeforeExecutionAndHistoryKeepsIt(t *testing.T) {
	probe := newIntentProbe("probe_tool")
	reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeRequire, MaxLength: DefaultIntentMaxLength}, probe)

	// The caller's map is what gets persisted into the assistant message.
	callerArgs := map[string]any{"path": "/tmp/x", "intent": "read the file"}
	result := reg.ExecuteWithContext(context.Background(), "probe_tool", callerArgs, "", "", nil)
	if result.IsError {
		t.Fatalf("call with intent must succeed: %s", result.ForLLM)
	}
	if _, present := probe.lastArgs[IntentFieldName]; present {
		t.Fatal("the tool must NOT receive the intent argument")
	}
	if probe.lastArgs["path"] != "/tmp/x" {
		t.Fatalf("the real arguments must survive, got %v", probe.lastArgs)
	}
	if _, present := callerArgs[IntentFieldName]; !present {
		t.Fatal("the caller's original map must keep intent so history keeps the rationale (F2.6)")
	}
}

// --- observe stage never rejects a missing intent ---

func TestObserveStageNeverRejectsMissingIntent(t *testing.T) {
	probe := newIntentProbe("probe_tool")
	reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeObserve, MaxLength: DefaultIntentMaxLength}, probe)

	result := reg.ExecuteWithContext(context.Background(), "probe_tool",
		map[string]any{"path": "/tmp/x"}, "", "", nil)
	if result.IsError {
		t.Fatalf("the observe stage must not reject a missing intent: %s", result.ForLLM)
	}
}

// --- F2.2 — the lifecycle tools never require intent ---

func TestLifecycleToolsNeverRequireIntent(t *testing.T) {
	for _, name := range []string{"set_goal", "goal_progress", "view_goal", "complete_goal"} {
		t.Run(name, func(t *testing.T) {
			tool := newIntentProbe(name)
			reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeRequire, MaxLength: DefaultIntentMaxLength}, tool)

			result := reg.ExecuteWithContext(context.Background(), name,
				map[string]any{"path": "/tmp/x"}, "", "", nil)
			if result.IsError {
				t.Fatalf("%s must not require intent (F2.2): %s", name, result.ForLLM)
			}
		})
	}
}

// --- the rollout is off by default: behaviour is unchanged ---

func TestFeatureOffLeavesToolCallsUnchanged(t *testing.T) {
	probe := newIntentProbe("probe_tool")
	reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeOff}, probe)

	result := reg.ExecuteWithContext(context.Background(), "probe_tool",
		map[string]any{"path": "/tmp/x"}, "", "", nil)
	if result.IsError {
		t.Fatalf("the default rollout must not change tool behaviour: %s", result.ForLLM)
	}
	for _, def := range reg.ToProviderDefs() {
		if def.Function.Name != "probe_tool" {
			continue
		}
		props, _ := def.Function.Parameters["properties"].(map[string]any)
		if _, ok := props[IntentFieldName]; ok {
			t.Fatal("the feature is off: the projection must not advertise intent")
		}
	}
}

// --- F2.12 class: a field the runtime never advertised is stripped, not rejected ---

func TestStrayIntentIsStrippedNotRejectedWhenFeatureOff(t *testing.T) {
	probe := newIntentProbe("probe_tool")
	reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeOff}, probe)

	result := reg.ExecuteWithContext(context.Background(), "probe_tool",
		map[string]any{"path": "/tmp/x", "intent": "unprompted"}, "", "", nil)
	if result.IsError {
		t.Fatalf("a stray intent must be stripped, not rejected: %s", result.ForLLM)
	}
	if _, present := probe.lastArgs[IntentFieldName]; present {
		t.Fatal("the stray intent must not reach the tool")
	}
}

// --- F2.4 — the length cap is enforced ---

func TestIntentLengthCapIsEnforced(t *testing.T) {
	probe := newIntentProbe("probe_tool")
	reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeRequire, MaxLength: 20}, probe)

	long := strings.Repeat("x", 21)
	result := reg.ExecuteWithContext(context.Background(), "probe_tool",
		map[string]any{"path": "/tmp/x", "intent": long}, "", "", nil)
	if !result.IsError {
		t.Fatal("an over-long intent must be rejected")
	}
	if !strings.Contains(result.ForLLM, "max length") {
		t.Fatalf("the error must mention the cap, got %q", result.ForLLM)
	}
}

// --- maxLength is advertised in the projected schema ---

func TestProjectedIntentDeclaresMaxLength(t *testing.T) {
	probe := newIntentProbe("probe_tool")
	reg := intentRegistryWith(t, IntentPolicy{Mode: IntentModeObserve, MaxLength: 123}, probe)

	for _, def := range reg.ToProviderDefs() {
		if def.Function.Name != "probe_tool" {
			continue
		}
		props, _ := def.Function.Parameters["properties"].(map[string]any)
		prop, _ := props[IntentFieldName].(map[string]any)
		if got, ok := prop["maxLength"].(int); !ok || got != 123 {
			t.Fatalf("maxLength = %v, want 123", prop["maxLength"])
		}
	}
}
