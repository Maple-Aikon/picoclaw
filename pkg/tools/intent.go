package tools

import (
	"fmt"
	"strings"

	"github.com/sipeed/picoclaw/pkg/config"
	"github.com/sipeed/picoclaw/pkg/providers"
)

// PR2 — the `intent` tool-call argument.
//
// Design source: memory/plan/tool-call-intent-field-grounding-token-economics-and-compaction-safe-history-design-20261201.md
// section E, as corrected by the async adversarial review
// (tmp/doubt-review-pr1-pr2-pr3-20261202.md, findings F2.1–F2.13).
//
// The feature is rolled out PER PROVIDER FAMILY. The failure mode of a
// *required* field that a family does not fill is TOTAL tool failure, not
// graceful degradation (F2.5), so `required` may only be enabled for a family
// whose fill rate has been measured.
//
// Three rules are non-negotiable:
//
//   - The 4 goal-lifecycle tools are ALWAYS exempt (F2.2). `goal_progress`
//     is the checkpoint trigger; requiring `intent` there would reject every
//     checkpoint call and silently disable the phase-boundary compaction that
//     depends on it.
//   - A tool that already declares its own `intent` property (MCP servers own
//     their schemas) is left completely alone (F2.3): we neither inject into
//     it nor strip from it.
//   - A field the runtime never advertised is STRIPPED, never rejected
//     (F2.12 class): rejecting a field the model was never told about is the
//     exact failure mode that made the `complete_goal` hint drift.

// IntentFieldName is the wire name of the grounding argument.
const IntentFieldName = "intent"

// DefaultIntentMaxLength caps the `intent` string when the config does not
// say otherwise. The cap matters because the value is persisted into
// message_parts.arguments, and therefore into the FTS index and the
// compaction prompt (F2.4).
const DefaultIntentMaxLength = 240

// IntentMode is the per-family rollout stage for the `intent` argument.
type IntentMode int

const (
	// IntentModeOff — `intent` is not advertised at all. Default.
	IntentModeOff IntentMode = iota
	// IntentModeObserve — `intent` is advertised as an optional documented
	// property so the fill rate can be measured per family. A missing
	// `intent` is never rejected.
	IntentModeObserve
	// IntentModeRequire — `intent` is advertised as required and a call
	// that omits it is rejected with ErrInvalidInput.
	IntentModeRequire
)

// IntentPolicy is the resolved rollout decision for one turn.
type IntentPolicy struct {
	// Mode is the rollout stage.
	Mode IntentMode
	// MaxLength caps the `intent` string in characters. 0 = no cap.
	MaxLength int
}

// Enabled reports whether `intent` is advertised for this turn.
func (p IntentPolicy) Enabled() bool { return p.Mode != IntentModeOff }

// Required reports whether `intent` must be present.
func (p IntentPolicy) Required() bool { return p.Mode == IntentModeRequire }

// EffectiveMaxLength returns the cap that applies to `intent`.
func (p IntentPolicy) EffectiveMaxLength() int {
	if p.MaxLength > 0 {
		return p.MaxLength
	}
	return DefaultIntentMaxLength
}

// ResolveIntentPolicy decides the rollout stage for a turn.
//
// families is every provider family that could serve the turn (the active
// candidate list). The rule is deliberately conservative:
//
//   - `require` is selected only when EVERY family that could serve the turn
//     is in the require list. A fallback to a family that was never measured
//     would otherwise reject every tool call.
//   - `observe` is selected when at least one family is enabled but not all
//     of them are proven.
//   - `off` otherwise.
func ResolveIntentPolicy(cfg *config.ToolIntentConfig, families []string) IntentPolicy {
	policy := IntentPolicy{Mode: IntentModeOff, MaxLength: DefaultIntentMaxLength}
	if cfg == nil {
		return policy
	}
	if cfg.MaxLength > 0 {
		policy.MaxLength = cfg.MaxLength
	}
	require := normalizeFamilySet(cfg.Require)
	observe := normalizeFamilySet(cfg.Observe)
	if len(require) == 0 && len(observe) == 0 {
		return policy
	}

	seen := 0
	allRequired := true
	anyEnabled := false
	for _, raw := range families {
		family := providers.NormalizeProvider(raw)
		if family == "" {
			continue
		}
		seen++
		_, isRequired := require[family]
		_, isObserved := observe[family]
		if isRequired {
			anyEnabled = true
			continue
		}
		allRequired = false
		if isObserved {
			anyEnabled = true
		}
	}
	if seen == 0 || !anyEnabled {
		return policy
	}
	if allRequired {
		policy.Mode = IntentModeRequire
	} else {
		policy.Mode = IntentModeObserve
	}
	return policy
}

func normalizeFamilySet(names []string) map[string]struct{} {
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(names))
	for _, raw := range names {
		family := providers.NormalizeProvider(raw)
		if family == "" {
			continue
		}
		out[family] = struct{}{}
	}
	return out
}

// intentSchemaProperty returns a fresh property definition for `intent`.
func intentSchemaProperty(maxLength int) map[string]any {
	description := "One short sentence stating why this tool call is needed now."
	if maxLength > 0 {
		description = fmt.Sprintf(
			"One short sentence (max %d characters) stating why this tool call is needed now.",
			maxLength,
		)
	}
	prop := map[string]any{
		"type":        "string",
		"description": description,
	}
	if maxLength > 0 {
		prop["maxLength"] = maxLength
	}
	return prop
}

// schemaDeclaresIntent reports whether the tool's OWN schema already declares
// an `intent` property. MCP servers own their schemas, so such a tool owns a
// real business argument called `intent` (F2.3).
func schemaDeclaresIntent(params map[string]any) bool {
	if params == nil {
		return false
	}
	props, ok := params["properties"].(map[string]any)
	if !ok {
		return false
	}
	_, exists := props[IntentFieldName]
	return exists
}

// injectIntentIntoParams returns the schema the LLM should see.
//
// The tool's own Parameters() map is NEVER mutated: the outer map, the
// `properties` map and the `required` slice are all rebuilt (F2.1). When the
// policy is off, the original map is returned untouched so the hot path
// costs nothing.
//
// Two kinds of tool are left completely alone:
//
//   - the 4 goal-lifecycle tools (F2.2). Their schemas are mirrored by a
//     hand-written prompt layer (the goal-phase hint), and keeping their
//     schemas byte-identical is what stops the two layers from drifting
//     again (the F2.12 failure class).
//   - a tool that already declares its own `intent` property, e.g. an MCP
//     server whose business argument happens to be called `intent` (F2.3).
func injectIntentIntoParams(toolName string, params map[string]any, policy IntentPolicy) map[string]any {
	if params == nil || !policy.Enabled() {
		return params
	}
	if IsLifecycleToolName(toolName) {
		return params
	}
	props, _ := params["properties"].(map[string]any)
	if props != nil {
		if _, exists := props[IntentFieldName]; exists {
			// The tool owns `intent` (MCP server schema). Leave it alone.
			return params
		}
	}

	cloned := make(map[string]any, len(params)+1)
	for key, value := range params {
		cloned[key] = value
	}

	newProps := make(map[string]any, len(props)+1)
	for key, value := range props {
		newProps[key] = value
	}
	newProps[IntentFieldName] = intentSchemaProperty(policy.EffectiveMaxLength())
	cloned["properties"] = newProps

	if policy.Required() {
		cloned["required"] = appendRequiredField(params["required"], IntentFieldName)
	}
	return cloned
}

// appendRequiredField returns a new `required` slice with field appended. The
// original slice is never modified.
func appendRequiredField(required any, field string) any {
	switch t := required.(type) {
	case []string:
		for _, existing := range t {
			if existing == field {
				return t
			}
		}
		out := make([]string, 0, len(t)+1)
		out = append(out, t...)
		out = append(out, field)
		return out
	case []any:
		for _, existing := range t {
			if s, ok := existing.(string); ok && s == field {
				return t
			}
		}
		out := make([]any, 0, len(t)+1)
		out = append(out, t...)
		out = append(out, field)
		return out
	case nil:
		return []string{field}
	default:
		return required
	}
}

// stripIntentFromArgs removes `intent` from a COPY of the caller's argument
// map and returns the copy together with the value that was removed.
//
// The copy is mandatory: pkg/tools/toolloop.go:191 hands the registry the
// caller's own `tc.Arguments` map, and that map is what gets persisted into
// the assistant message. Stripping in place would erase the rationale from
// history (F2.6).
func stripIntentFromArgs(args map[string]any) (map[string]any, string, bool) {
	if args == nil {
		return nil, "", false
	}
	raw, present := args[IntentFieldName]
	if !present {
		return args, "", false
	}
	value, _ := raw.(string)
	cloned := make(map[string]any, len(args))
	for key, v := range args {
		cloned[key] = v
	}
	delete(cloned, IntentFieldName)
	return cloned, value, true
}

// prepareIntentArgs applies the `intent` contract for one tool call.
//
// It returns the argument map the tool should actually receive. The caller's
// map is never modified.
//
// Ordering matters (F2.7): the allowlist gate and the tool-existence check
// already ran in ExecuteWithContext, so a phase-blocked tool still reports
// "temporarily unavailable" rather than "missing intent" — the intent error
// must not leak phase state to the model.
func (r *ToolRegistry) prepareIntentArgs(
	name string,
	tool Tool,
	args map[string]any,
) (map[string]any, error) {
	policy := r.IntentPolicy()

	// F2.3 — a tool that owns `intent` keeps it (MCP server schema). Its
	// own schema declares the property, so it is a real business argument
	// and must reach the server untouched.
	if schemaDeclaresIntent(tool.Parameters()) {
		return args, nil
	}

	execArgs, intent, present := stripIntentFromArgs(args)

	if present {
		if _, isString := args[IntentFieldName].(string); !isString {
			return nil, fmt.Errorf(
				"property %q must be of type string",
				IntentFieldName,
			)
		}
		// The cap is enforced even when the rollout stage is `off`, because the
		// value is persisted into the caller's original arguments and therefore
		// into message_parts.arguments, the FTS index and the compaction prompt
		// (F2.4).
		maxLength := policy.EffectiveMaxLength()
		if len(intent) > maxLength {
			return nil, fmt.Errorf(
				"property %q exceeds max length %d characters (got %d)",
				IntentFieldName,
				maxLength,
				len(intent),
			)
		}
	}

	if !policy.Enabled() {
		// The rollout stage is `off`: `intent` was never advertised, so a
		// stray one is STRIPPED rather than rejected. Rejecting a field the
		// runtime never advertised is exactly the F2.12 failure class — the
		// model sends a field the runtime refuses — and the field carries no
		// business meaning for a tool whose schema does not declare it.
		return execArgs, nil
	}

	// F2.2 — the lifecycle tools are never REQUIRED. Their schemas are
	// mirrored by a hand-written prompt layer, and `goal_progress` is the
	// checkpoint trigger: requiring `intent` there would reject every
	// checkpoint call and silently disable phase-boundary compaction.
	// `intent` is still stripped, because their schema does not declare
	// the field and would otherwise reject it as an unknown property.
	exempt := IsLifecycleToolName(name)

	if exempt || !policy.Required() {
		// Observe mode: the model may or may not send `intent`. It is
		// still stripped, because the tool's own schema does not know
		// the field and would otherwise reject it as an unknown property.
		return execArgs, nil
	}
	if strings.TrimSpace(intent) == "" {
		return nil, fmt.Errorf(
			"missing required property %q: state one short sentence explaining why this tool call is needed",
			IntentFieldName,
		)
	}
	return execArgs, nil
}
