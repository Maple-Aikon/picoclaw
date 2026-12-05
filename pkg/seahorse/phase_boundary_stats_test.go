package seahorse

// PR3 §R.23 — the boundary detector must be able to REPORT what it saw and
// what it refused to guess.
//
// External review r2 (F104, F115, F116) showed that the plan described
// counters (ambiguous_result_rows, legacy_notice_rows) that had nowhere to
// go, and that two failure modes were untested:
//
//   - a call with MORE THAN ONE result in the same conversation is
//     contradictory; the detector must skip it, not pick one;
//   - a tool_call_id that also exists in ANOTHER conversation must not
//     pair a call with a foreign result.
//
// The stats struct (phaseBoundaryStats) is the place those counters live;
// these tests read it through phaseBoundaryCalls, which is the single
// detector both GetPhaseBoundaries and collectPhaseSegments call.
//
// ---------------------------------------------------------------------------

import (
	"context"
	"testing"

	toolshared "github.com/sipeed/picoclaw/pkg/tools/shared"
)

// phaseAddGoalProgressCallWithID writes a goal_progress tool_use message
// with an EXPLICIT tool_call_id, so a test can reuse the same id in two
// conversations (the shape that an unconstrained join would cross-wire).
//
// It returns the tool_use message id.
func phaseAddGoalProgressCallWithID(t *testing.T, s *Store, convID int64, callID string) int64 {
	t.Helper()
	ctx := context.Background()

	assistant, err := s.AddMessageWithParts(ctx, convID, "assistant", []MessagePart{
		{Type: "tool_use", Name: phaseToolNameGoalProgress, Arguments: `{"completed_steps":["x"]}`, ToolCallID: callID},
	}, 0)
	if err != nil {
		t.Fatalf("add gp assistant: %v", err)
	}
	return assistant.ID
}

// phaseAddToolResult writes a tool_result message with an explicit
// tool_call_id and text.
func phaseAddToolResult(t *testing.T, s *Store, convID int64, callID, text string) int64 {
	t.Helper()
	ctx := context.Background()

	result, err := s.AddMessageWithParts(ctx, convID, "tool", []MessagePart{
		{Type: "tool_result", Text: text, ToolCallID: callID},
	}, 0)
	if err != nil {
		t.Fatalf("add tool_result: %v", err)
	}
	return result.ID
}

// TestPhaseBoundaries_SameConversationDuplicateResultsAreAmbiguous covers
// F115: a call with TWO results in the same conversation is contradictory.
//
// The detector must NOT pick one of them (even when one of them says
// "success") — a wrong guess cuts the conversation at a point that was
// never a phase end. The call is skipped and counted.
func TestPhaseBoundaries_SameConversationDuplicateResultsAreAmbiguous(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-gp-duplicate-results")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	convID := conv.ConversationID

	const callID = "call_gp_duplicate_results"
	phaseAddGoalProgressCallWithID(t, s, convID, callID)
	phaseAddToolResult(t, s, convID, callID, phaseGoalProgressSuccessText())
	phaseAddToolResult(t, s, convID, callID, phaseGoalProgressSuccessText())

	calls, stats, err := s.phaseBoundaryCalls(ctx, convID)
	if err != nil {
		t.Fatalf("phaseBoundaryCalls: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("phaseBoundaryCalls = %v, want 0 boundaries (the call has 2 results)", calls)
	}
	if stats.TotalCalls != 1 {
		t.Errorf("stats.TotalCalls = %d, want 1", stats.TotalCalls)
	}
	if stats.AmbiguousResultRows != 2 {
		t.Errorf("stats.AmbiguousResultRows = %d, want 2 (both result rows of the ambiguous call)",
			stats.AmbiguousResultRows)
	}
	if stats.AcceptedCalls != 0 {
		t.Errorf("stats.AcceptedCalls = %d, want 0", stats.AcceptedCalls)
	}
}

// TestPhaseBoundaries_AmbiguousSuccessAndFailurePairIsAmbiguous covers the
// nastier shape of F115: ONE of the two results says "success" and the other
// says "failed".
//
// A detector that classified per RESULT (instead of per CALL) would accept
// the successful one and cut the conversation there. The call is ambiguous,
// so it is skipped entirely.
func TestPhaseBoundaries_AmbiguousSuccessAndFailurePairIsAmbiguous(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-gp-ambiguous-pair")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	convID := conv.ConversationID

	const callID = "call_gp_ambiguous_pair"
	phaseAddGoalProgressCallWithID(t, s, convID, callID)
	phaseAddToolResult(t, s, convID, callID, phaseGoalProgressSuccessText())
	phaseAddToolResult(t, s, convID, callID, phaseGoalProgressFailedText())

	calls, stats, err := s.phaseBoundaryCalls(ctx, convID)
	if err != nil {
		t.Fatalf("phaseBoundaryCalls: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("phaseBoundaryCalls = %v, want 0 boundaries (success+failure pair is contradictory)", calls)
	}
	if stats.AmbiguousResultRows != 2 {
		t.Errorf("stats.AmbiguousResultRows = %d, want 2", stats.AmbiguousResultRows)
	}
	if stats.FailedCalls != 0 {
		t.Errorf("stats.FailedCalls = %d, want 0 (the call is ambiguous, not failed)", stats.FailedCalls)
	}
}

// TestPhaseBoundaries_ResultFromAnotherConversationIsNotPaired covers F104:
// the tool_result side of the join is constrained to the SAME conversation
// as the tool_use.
//
// Measured on the live DB: 239 tool_call_ids appear in more than one
// conversation, so an unconstrained join pairs a call with a foreign result
// — a boundary at a message that belongs to a different conversation.
func TestPhaseBoundaries_ResultFromAnotherConversationIsNotPaired(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	convA, err := s.GetOrCreateConversation(ctx, "agent:phase-gp-cross-conv-a")
	if err != nil {
		t.Fatalf("GetOrCreateConversation(a): %v", err)
	}
	convB, err := s.GetOrCreateConversation(ctx, "agent:phase-gp-cross-conv-b")
	if err != nil {
		t.Fatalf("GetOrCreateConversation(b): %v", err)
	}

	// The SAME tool_call_id in both conversations. Only conversation A has
	// a persisted result; B's call is still waiting for its own.
	const callID = "call_gp_cross_conversation"
	phaseAddGoalProgressCallWithID(t, s, convA.ConversationID, callID)
	phaseAddToolResult(t, s, convA.ConversationID, callID, phaseGoalProgressSuccessText())
	phaseAddGoalProgressCallWithID(t, s, convB.ConversationID, callID)

	callsA, statsA, err := s.phaseBoundaryCalls(ctx, convA.ConversationID)
	if err != nil {
		t.Fatalf("phaseBoundaryCalls(a): %v", err)
	}
	if len(callsA) != 1 {
		t.Errorf("phaseBoundaryCalls(a) = %v, want exactly 1 boundary (its own result)", callsA)
	}
	if statsA.AcceptedCalls != 1 {
		t.Errorf("statsA.AcceptedCalls = %d, want 1", statsA.AcceptedCalls)
	}

	callsB, statsB, err := s.phaseBoundaryCalls(ctx, convB.ConversationID)
	if err != nil {
		t.Fatalf("phaseBoundaryCalls(b): %v", err)
	}
	if len(callsB) != 0 {
		t.Errorf("phaseBoundaryCalls(b) = %v, want 0 boundaries (its result lives in another conversation)",
			callsB)
	}
	if statsB.MissingResultCalls != 1 {
		t.Errorf("statsB.MissingResultCalls = %d, want 1 (the foreign result must not satisfy it)",
			statsB.MissingResultCalls)
	}
}

// TestPhaseBoundaries_NoticeQuotedInTheBodyIsStillBoundary covers F103 at
// the DB level: a successful extend whose LLM-authored progress body QUOTES
// a notice verbatim is still a boundary.
//
// The notices are looked for in the producer-controlled region only
// (header + notices). The body is written by the LLM, so a body that
// happens to mention the sentence must not disqualify a real boundary.
func TestPhaseBoundaries_NoticeQuotedInTheBodyIsStillBoundary(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-gp-body-quote")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	convID := conv.ConversationID

	quoted := phaseGoalProgressProducerText(nil,
		"Checked the earlier note. "+toolshared.GoalProgressNoExtensionNotice)
	msgID, _ := phaseAddGoalProgressCall(t, s, convID, quoted)

	calls, stats, err := s.phaseBoundaryCalls(ctx, convID)
	if err != nil {
		t.Fatalf("phaseBoundaryCalls: %v", err)
	}
	if len(calls) != 1 {
		t.Fatalf("phaseBoundaryCalls = %v, want exactly 1 boundary (the notice is in the body)", calls)
	}
	if calls[0].MessageID != msgID {
		t.Errorf("boundary message id = %d, want %d", calls[0].MessageID, msgID)
	}
	if stats.AcceptedCalls != 1 {
		t.Errorf("stats.AcceptedCalls = %d, want 1", stats.AcceptedCalls)
	}
	// The tripwire fires: the text carries a notice OUTSIDE the producer
	// region. It only CLASSIFIES the row.
	if stats.LegacyNoticeRows != 1 {
		t.Errorf("stats.LegacyNoticeRows = %d, want 1 (the body quotes a notice)", stats.LegacyNoticeRows)
	}
}

// TestPhaseBoundaries_ProducerRegionNoticeIsNotBoundary is the negative
// twin of the test above: the SAME sentence in the PRODUCER region (i.e.
// where the producer writes it) DOES disqualify the boundary.
//
// Together the two tests pin the scope: it is the POSITION of the notice
// that decides, not the notice itself.
func TestPhaseBoundaries_ProducerRegionNoticeIsNotBoundary(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-gp-producer-region")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	convID := conv.ConversationID

	phaseAddGoalProgressCall(t, s, convID,
		phaseGoalProgressProducerText([]string{toolshared.GoalProgressNoExtensionNotice}, "Completed one step."))

	calls, stats, err := s.phaseBoundaryCalls(ctx, convID)
	if err != nil {
		t.Fatalf("phaseBoundaryCalls: %v", err)
	}
	if len(calls) != 0 {
		t.Errorf("phaseBoundaryCalls = %v, want 0 boundaries (the notice is producer-controlled)", calls)
	}
	if stats.FailedCalls != 1 {
		t.Errorf("stats.FailedCalls = %d, want 1", stats.FailedCalls)
	}
	if stats.LegacyNoticeRows != 0 {
		t.Errorf("stats.LegacyNoticeRows = %d, want 0 (the notice is inside the producer region)",
			stats.LegacyNoticeRows)
	}
}

// TestPhaseBoundaries_StatsCountEveryOutcome pins the accounting: every
// goal_progress call of a conversation lands in exactly one bucket.
//
// The buckets are: accepted (a real boundary), failed (a result that is not
// a successful extend), missing (no result at all) and ambiguous (more than
// one result).
func TestPhaseBoundaries_StatsCountEveryOutcome(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-gp-stats")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	convID := conv.ConversationID

	phaseAddGoalProgressCall(t, s, convID, phaseGoalProgressSuccessText()) // accepted
	phaseAddGoalProgressCall(t, s, convID, phaseGoalProgressFailedText())  // failed
	phaseAddGoalProgressCall(t, s, convID, "")                             // missing
	// A notice in the PRODUCER region: the call succeeded but granted no
	// budget, so the phase never moved.
	phaseAddGoalProgressCall(t, s, convID,
		phaseGoalProgressProducerText([]string{toolshared.GoalProgressNoBudgetNotice}, "Completed one step.")) // failed (notice)

	_, stats, err := s.phaseBoundaryCalls(ctx, convID)
	if err != nil {
		t.Fatalf("phaseBoundaryCalls: %v", err)
	}
	if stats.TotalCalls != 4 {
		t.Errorf("stats.TotalCalls = %d, want 4", stats.TotalCalls)
	}
	if stats.AcceptedCalls != 1 {
		t.Errorf("stats.AcceptedCalls = %d, want 1", stats.AcceptedCalls)
	}
	if stats.FailedCalls != 2 {
		t.Errorf("stats.FailedCalls = %d, want 2", stats.FailedCalls)
	}
	if stats.MissingResultCalls != 1 {
		t.Errorf("stats.MissingResultCalls = %d, want 1", stats.MissingResultCalls)
	}
	if stats.AmbiguousResultRows != 0 {
		t.Errorf("stats.AmbiguousResultRows = %d, want 0", stats.AmbiguousResultRows)
	}
}
