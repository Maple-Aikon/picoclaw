package config

// ToolIntentConfig configures the staged rollout of the `intent` tool-call
// argument.
//
// The rollout is PER PROVIDER FAMILY, never global. The blast radius of a
// *required* field that a family does not emit is TOTAL tool failure, not
// graceful degradation, so a family may only be promoted to "require" after
// its fill rate has been measured (design finding F2.5).
//
// Modes per family:
//
//   - observe: `intent` is advertised in the projected tool schema as an
//     optional documented property. The fill rate can be measured per
//     family. A missing `intent` is never rejected.
//   - require: `intent` is advertised as required and a call that omits it
//     is rejected with ErrInvalidInput.
//
// Both modes strip `intent` before the tool executes; the rationale stays in
// the caller's original arguments, so history keeps it.
//
// The 4 goal-lifecycle tools (set_goal, goal_progress, view_goal,
// complete_goal) are ALWAYS exempt: requiring `intent` on goal_progress
// would reject every checkpoint call, silently disabling the phase-boundary
// compaction that depends on it (design finding F2.2).
//
// Design: memory/plan/tool-call-intent-field-grounding-token-economics-and-compaction-safe-history-design-20261201.md
// section E (PR2).
type ToolIntentConfig struct {
	// Observe lists provider families that receive an optional `intent`.
	// Example: ["minimax-anthropic"]
	Observe []string `json:"observe,omitempty" yaml:"observe,omitempty"`

	// Require lists provider families that receive a required `intent`.
	// Example: ["minimax-anthropic"]
	Require []string `json:"require,omitempty" yaml:"require,omitempty"`

	// MaxLength caps the `intent` string in characters. 0 = default (240).
	// The cap exists because the value is persisted into
	// message_parts.arguments, and therefore into the FTS index and the
	// compaction prompt.
	MaxLength int `json:"max_length,omitempty" yaml:"max_length,omitempty"`
}
