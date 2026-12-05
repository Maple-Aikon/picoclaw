package toolshared

import "strings"

// Vocabulary of the `goal_progress` tool result.
//
// The goal_progress tool writes a short, machine-readable status line into
// its tool result. Two independent components read that line:
//
//   - the PRODUCER (pkg/agent/goal/tools.go) writes it;
//   - the MATCHER (pkg/seahorse) reads persisted tool_result rows back to
//     decide where a goal phase ended.
//
// When the two disagree, phase compaction silently cuts the conversation in
// the wrong place. Keeping the strings in ONE place — here — is what makes
// that impossible.
//
// PR3 §R.20.9: a goal phase boundary is a goal_progress call that SUCCEEDED
// and actually extended the iteration cap. That is exactly when the
// agent-side phase resolver flips CHECKPOINT -> OPEN. The producer appends
// one of three notices when NO extension happened; the matcher must reject
// all three.
//
// PR3 §R.21 (2026-12-05): two properties of these strings are load bearing
// and were both violated before:
//
//  1. The matcher used HasSuffix. The text stored in the DB is NOT the
//     producer's raw summary — the tool registry appends a soft-prompt tip
//     AFTER the producer returned (pkg/tools/registry.go), so a notice that
//     used to sit at the very END of the text is no longer the suffix.
//     Measured on the live DB: 409 of 464 successful goal_progress rows
//     carry such a tip. HasSuffix called those rows boundaries — a wrong
//     cut of the conversation. The matcher therefore uses Contains.
//
//  2. Tool results are truncated from the END when they exceed
//     max_tool_result_length (production config: 5000 chars). Measured on
//     the live DB: 61 of 464 goal_progress rows are truncated, i.e. a
//     notice written at the end could be cut away and the row would look
//     exactly like a boundary. The producer therefore writes every notice
//     BEFORE the progress body, right under the first line, so truncation
//     cannot take it away.
//
// The notice constants are LINE CONTENT without a leading newline: the
// producer supplies the separators itself, and a leading newline would make
// the constant fail to match the legacy rows (written before this change)
// that carry the notice directly after the header line.
const (
	// GoalProgressSuccessPrefix is the prefix of the tool_result text of a
	// SUCCESSFUL goal_progress call:
	//
	//	"Logged progress entry #<n> for session <key>."
	//
	// The body is the LLM-authored progress entry, so only the prefix is
	// stable.
	GoalProgressSuccessPrefix = "Logged progress entry #"

	// GoalProgressNoExtensionNotice is written when the call succeeded and
	// the progress entry was recorded, but the iteration cap could NOT be
	// extended (the ceiling was reached). The phase stays CHECKPOINT, so
	// this is NOT a phase boundary.
	//
	// The text is unchanged from the original producer string; only the
	// leading newline was dropped (it is now supplied by the producer's
	// layout). Contains still matches the legacy rows, where the notice was
	// written as "\nNo further extension is possible this turn.".
	GoalProgressNoExtensionNotice = "No further extension is possible this turn."

	// GoalProgressNoBudgetNotice is written when remaining_steps was
	// empty: the progress entry was recorded but no iteration budget was
	// granted, so the phase stays CHECKPOINT and this is NOT a phase
	// boundary.
	GoalProgressNoBudgetNotice = "Progress recorded, but no iteration budget was granted: " +
		"remaining_steps was empty, only a non-empty remaining_steps can extend the cap. " +
		"To keep working, call goal_progress again with at least one concrete remaining step. " +
		"If the work is finished, or you need the user to decide/review before continuing, " +
		"call complete_goal instead (its summary accepts a 'Waiting for X to review Y' message)."

	// GoalProgressNoExtendRequestedNotice is written when no extension was
	// even attempted, so no additional iteration budget was granted.
	//
	// Two producer paths reach it:
	//   - there is no iteration extender on the context at all (the tool was
	//     invoked outside the agent loop, so no cap could be touched);
	//   - the extender allows an extension but the requested amount is zero
	//     (a misconfigured MaxIterations), which the runtime rejects because
	//     n <= 0 means "no extension".
	//
	// Before this notice existed both paths produced a result text with NO
	// marker at all, so the matcher classified them as phase boundaries and
	// the conversation was cut where the phase had NOT ended.
	GoalProgressNoExtendRequestedNotice = "No iteration cap extension was requested for this call, " +
		"so no additional iteration budget was granted."
)

// GoalProgressBodyMarker starts the LLM-authored progress body.
//
// The producer lays the result out as:
//
//	<header>\n<notice>...\n\n### Progress <ts>\n<body...>
//
// Everything from this marker on is written by the LLM (the progress entry
// the model authored), so it is NOT producer-controlled.
const GoalProgressBodyMarker = "\n\n### Progress "

// GoalProgressParagraphSeparator is the blank line the producer writes
// between its own lines (header + notices) and the body.
const GoalProgressParagraphSeparator = "\n\n"

// GoalProgressProducerRegion returns the producer-controlled part of a
// goal_progress tool_result: the header line plus the notices.
//
// PR3 §R.23 (F103, external review r2): the notices must be looked for in
// this region ONLY. The body is authored by the LLM, and an LLM that quotes
// a notice verbatim in its progress entry must not turn a real boundary into
// a non-boundary — measured reasoning: matching the whole text produced a
// FALSE NEGATIVE on exactly the rows that matter most (a successful extend
// whose body happens to mention "No further extension is possible this
// turn.").
//
// The region ends at the first body marker. When the body marker is absent
// (truncated body, or a legacy row) the region ends at the first blank
// line; when there is no blank line either, the whole text is the region.
func GoalProgressProducerRegion(text string) string {
	if i := strings.Index(text, GoalProgressBodyMarker); i >= 0 {
		return text[:i]
	}
	if i := strings.Index(text, GoalProgressParagraphSeparator); i >= 0 {
		return text[:i]
	}
	return text
}

// IsGoalProgressPhaseBoundary reports whether a persisted goal_progress
// tool_result marks the end of a goal phase.
//
// It is true only when the call succeeded AND no "no extension" / "no
// budget" / "no extend requested" notice is present — i.e. when the
// iteration cap really was extended and the agent-side phase resolver
// flipped CHECKPOINT -> OPEN.
//
// The notices are matched with Contains, not HasSuffix: wrappers append
// their own text to the stored result (the tool registry's soft-prompt tip,
// the truncation warning), so a notice that is present but not last is still
// a notice. Plan PR3 §R.20.9 specifies exactly this predicate.
//
// PR3 §R.23 (F103): the Contains check runs on the PRODUCER-CONTROLLED
// region only (GoalProgressProducerRegion) — a notice quoted inside the
// LLM-authored body does not disqualify the row.
func IsGoalProgressPhaseBoundary(text string) bool {
	if !strings.HasPrefix(text, GoalProgressSuccessPrefix) {
		return false
	}
	region := GoalProgressProducerRegion(text)
	if strings.Contains(region, GoalProgressNoExtensionNotice) {
		return false
	}
	if strings.Contains(region, GoalProgressNoBudgetNotice) {
		return false
	}
	if strings.Contains(region, GoalProgressNoExtendRequestedNotice) {
		return false
	}
	return true
}

// HasNoticeOutsideProducerRegion reports whether the text carries one of
// the three notices OUTSIDE the producer-controlled region.
//
// PR3 §R.23 (F116): this is a TRIPWIRE, not a policy input.
//
// A LEGACY row (written before the notices moved to the head of the text)
// carries its notice in the body region, and such a row is accepted as a
// boundary even though no extend happened. But an LLM body that merely
// QUOTES a notice produces the exact same observable signal. The two are
// not distinguishable with this counter.
//
// Therefore the counter must CLASSIFY rows, never widen the predicate
// automatically: widening the scope back to the whole text recreates the
// false negative F103 was introduced to prevent (a real boundary lost
// because the body happened to mention the sentence).
func HasNoticeOutsideProducerRegion(text string) bool {
	region := GoalProgressProducerRegion(text)
	for _, notice := range []string{
		GoalProgressNoExtensionNotice,
		GoalProgressNoBudgetNotice,
		GoalProgressNoExtendRequestedNotice,
	} {
		if strings.Contains(text, notice) && !strings.Contains(region, notice) {
			return true
		}
	}
	return false
}
