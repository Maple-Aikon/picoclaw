package toolshared

import "testing"

// TestIsGoalProgressPhaseBoundary pins the predicate that decides whether a
// persisted `goal_progress` tool_result marks a goal-phase boundary.
//
// The contract (plan PR3 §R.20.9): a boundary is a goal_progress call that
// SUCCEEDED and actually extended the iteration cap. The producer appends a
// notice when NO extension happened, and the matcher must reject any text
// that carries one.
//
// The notices are matched with Contains, not HasSuffix, and that is load
// bearing: the text stored in the DB is NOT the producer's raw summary.
// The tool registry appends a soft-prompt tip AFTER the producer returned
// (pkg/tools/registry.go), so a notice that used to sit at the very END of
// the text is no longer the suffix. HasSuffix silently turned those rows
// into boundaries — a wrong cut of the conversation.
//
// The producer places every notice BEFORE the progress body (right after
// the first line), because tool results are truncated from the END when
// they exceed max_tool_result_length: a notice at the end would be cut
// away and the row would look like a boundary.
func TestIsGoalProgressPhaseBoundary(t *testing.T) {
	clean := GoalProgressSuccessPrefix + "3 for session sess-abc.\n\nCompleted the write step."

	// A wrapper that appends its own text after the producer's summary.
	// Measured on the live DB: 409 of 464 successful goal_progress rows
	// carry such a tip.
	tip := "\n\n[Tip] First successful pattern for this tool/signature."

	// The truncation warning pkg/agent appends when a tool result exceeds
	// max_tool_result_length. It lands at the very end, and it REPLACES
	// whatever the producer wrote after the truncation point.
	truncated := "\n\n[SYSTEM WARNING: Tool result was truncated because it exceeded the 5000 character limit.]"

	cases := []struct {
		name string
		text string
		want bool
	}{
		{
			name: "clean success is a boundary",
			text: clean,
			want: true,
		},
		{
			name: "empty text is not a boundary",
			text: "",
			want: false,
		},
		{
			name: "failed call is not a boundary",
			text: "invalid arguments for tool goal_progress: remaining_steps is required and must be non-empty",
			want: false,
		},
		{
			name: "temporarily unavailable is not a boundary",
			text: "tool goal_progress is temporarily unavailable",
			want: false,
		},
		{
			name: "success with no-extension notice is not a boundary",
			text: clean[:len(clean)-len("\n\nCompleted the write step.")] +
				GoalProgressNoExtensionNotice + "\n\nCompleted the write step.",
			want: false,
		},
		{
			name: "success with no-budget notice is not a boundary",
			text: clean[:len(clean)-len("\n\nCompleted the write step.")] +
				GoalProgressNoBudgetNotice + "\n\nCompleted the write step.",
			want: false,
		},
		{
			name: "success with no-extend-requested notice is not a boundary",
			text: clean[:len(clean)-len("\n\nCompleted the write step.")] +
				GoalProgressNoExtendRequestedNotice + "\n\nCompleted the write step.",
			want: false,
		},
		{
			name: "success with both notices is not a boundary",
			text: clean[:len(clean)-len("\n\nCompleted the write step.")] +
				GoalProgressNoExtensionNotice + GoalProgressNoBudgetNotice +
				"\n\nCompleted the write step.",
			want: false,
		},
		{
			// THE REGRESSION: the notice is not the suffix any more —
			// the registry appended its tip after it. HasSuffix said
			// "boundary", which cut the conversation at a point where
			// the phase had NOT ended.
			name: "no-extension notice followed by a wrapper tip is not a boundary",
			text: clean[:len(clean)-len("\n\nCompleted the write step.")] +
				GoalProgressNoExtensionNotice + tip +
				"\n\nCompleted the write step.",
			want: false,
		},
		{
			name: "no-budget notice followed by a wrapper tip is not a boundary",
			text: clean[:len(clean)-len("\n\nCompleted the write step.")] +
				GoalProgressNoBudgetNotice + tip +
				"\n\nCompleted the write step.",
			want: false,
		},
		{
			// The notice sits BEFORE the body, so truncation (which cuts
			// the END) cannot take it away. The row stays decidable.
			name: "notice survives truncation of the body",
			text: clean[:len(clean)-len("\n\nCompleted the write step.")] +
				GoalProgressNoExtensionNotice +
				"\n\nCompleted the write step." + truncated,
			want: false,
		},
		{
			name: "truncated success without a notice is still a boundary",
			text: clean + truncated,
			want: true,
		},
		{
			// PR3 §R.23 (F103): the notices are looked for in the
			// PRODUCER-CONTROLLED region only. This row has a clean
			// header and the notice quoted inside the LLM-authored body
			// — the extend really happened, so it IS a boundary.
			//
			// The OLD behaviour (Contains over the whole text) said
			// "not a boundary" here: a FALSE NEGATIVE on exactly the
			// rows that matter (a successful extend whose progress entry
			// happens to quote the sentence).
			name: "notice quoted in the LLM body does not disqualify the boundary",
			text: GoalProgressSuccessPrefix + "1 for session s.\n\n" +
				GoalProgressNoExtensionNotice + "\nbody continues here",
			want: true,
		},
		{
			// The real producer layout: header, notice, blank line, body.
			// The notice is producer-controlled ⇒ it disqualifies.
			name: "notice in the producer region of the real layout is not a boundary",
			text: GoalProgressSuccessPrefix + "1 for session s.\n" +
				GoalProgressNoExtensionNotice + "\n\n### Progress 2026-01-01T00:00:00Z\nCompleted: x",
			want: false,
		},
		{
			// Same layout, but the LLM quotes the notice inside the body.
			name: "notice quoted in the body of the real layout is still a boundary",
			text: GoalProgressSuccessPrefix + "1 for session s.\n\n### Progress 2026-01-01T00:00:00Z\n" +
				"Note: " + GoalProgressNoExtensionNotice,
			want: true,
		},
		{
			name: "text that merely mentions the prefix in the middle is not a boundary",
			text: "the tool said " + GoalProgressSuccessPrefix + " earlier",
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsGoalProgressPhaseBoundary(tc.text); got != tc.want {
				t.Errorf("IsGoalProgressPhaseBoundary() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestGoalProgressNoticesHaveNoLeadingNewline pins the shape of the notice
// constants: they are LINE CONTENT, not pre-formatted fragments.
//
// The producer places a notice right after the first line of the result
// and supplies the separators itself. If a notice carried its own leading
// newline, the placement would produce a blank line, and — worse — the
// legacy rows (written before this change) contain the OLD value with the
// newline. Matching with Contains means the constant must be the SHORTEST
// form that is a substring of both the legacy text and the new text.
func TestGoalProgressNoticesHaveNoLeadingNewline(t *testing.T) {
	for name, notice := range map[string]string{
		"no-extension":  GoalProgressNoExtensionNotice,
		"no-budget":     GoalProgressNoBudgetNotice,
		"no-extend-req": GoalProgressNoExtendRequestedNotice,
	} {
		if len(notice) == 0 {
			t.Errorf("%s notice is empty", name)
		}
		if notice[0] == '\n' {
			t.Errorf("%s notice must not start with a newline: %q", name, notice)
		}
	}
}

// TestGoalProgressProducerRegion pins where the producer-controlled region
// ends.
//
// PR3 §R.23 (F103): the region is the header + notices. The body is
// LLM-authored, so a notice quoted there must not disqualify a real
// boundary.
func TestGoalProgressProducerRegion(t *testing.T) {
	cases := []struct {
		name string
		text string
		want string
	}{
		{
			name: "real producer layout ends at the body marker",
			text: GoalProgressSuccessPrefix + "1 for session s.\n" +
				GoalProgressNoExtensionNotice + "\n\n### Progress 2026-01-01T00:00:00Z\nbody",
			want: GoalProgressSuccessPrefix + "1 for session s.\n" +
				GoalProgressNoExtensionNotice,
		},
		{
			name: "no body marker falls back to the first blank line",
			text: GoalProgressSuccessPrefix + "1 for session s.\n\nCompleted the write step.",
			want: GoalProgressSuccessPrefix + "1 for session s.",
		},
		{
			name: "no blank line at all means the whole text is the region",
			text: GoalProgressSuccessPrefix + "1 for session s.",
			want: GoalProgressSuccessPrefix + "1 for session s.",
		},
		{
			name: "empty text",
			text: "",
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := GoalProgressProducerRegion(tc.text); got != tc.want {
				t.Errorf("GoalProgressProducerRegion() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestGoalProgressNoticesHaveNoLeadingNewline pins the shape of the notice
