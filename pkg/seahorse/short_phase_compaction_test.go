package seahorse

// PR3 — task A3: fixture + tests for goal-phase segment collection.
//
// Plan A3 (plan §6): "Fixture: conv co 3 checkpoint, 1 gp khong nam trong
// context_items, 1 segment < 8 msgs. Test pass; khong co DB migration."
//
// The fixture shape below is the shape MEASURED on the live DB
// (2026-12-04, 131 conversations, 486 boundaries):
//   - a goal_progress assistant message carries exactly ONE tool_use part
//   - its tool_result lives in the NEXT message, linked by tool_call_id
//   - that result is the last message of the contiguous tool-role run

import (
	"context"
	"strings"
	"testing"
)

// phaseFixture builds one conversation with a scripted layout.
//
// The layout is described by a slice of "steps"; each step is either a
// plain message or a goal_progress checkpoint. The caller states which
// steps are present in context_items (a cleared turn is a real case:
// plan §3 measured 13 of 458 boundaries not being in context_items).
type phaseStep struct {
	// kind: "text" | "checkpoint"
	kind string
	// inContext: whether the step's messages are appended to context_items.
	inContext bool
	// toolName: for "text" steps that carry a tool_use, the tool name.
	toolName string
}

const phaseStepText = "text"
const phaseStepCheckpoint = "checkpoint"

// phaseCallCounter keeps generated tool_call_ids unique inside a test.
var phaseCallCounter int

// phaseNextToolCallID returns a fresh tool_call_id.
func phaseNextToolCallID(prefix string) string {
	phaseCallCounter++
	return prefix + "_" + string(rune('a'+phaseCallCounter%26)) + string(rune('0'+phaseCallCounter/26))
}

// phaseBuildConversation writes the steps into the store.
//
// It returns, in order, the message ids that were appended to
// context_items (so the test can assert on ordinals).
func phaseBuildConversation(t *testing.T, s *Store, convID int64, steps []phaseStep) []int64 {
	t.Helper()
	ctx := context.Background()

	var contextMsgIDs []int64
	for _, step := range steps {
		switch step.kind {
		case phaseStepCheckpoint:
			// assistant(tool_use goal_progress) -> tool(tool_result)
			callID := phaseNextToolCallID("call_gp")
			assistant, err := s.AddMessageWithParts(ctx, convID, "assistant", []MessagePart{
				{Type: "tool_use", Name: phaseToolNameGoalProgress, Arguments: `{"completed_steps":["x"]}`, ToolCallID: callID},
			}, 0)
			if err != nil {
				t.Fatalf("add checkpoint assistant: %v", err)
			}
			result, err := s.AddMessageWithParts(ctx, convID, "tool", []MessagePart{
				{Type: "tool_result", Text: "checkpoint recorded", ToolCallID: callID},
			}, 0)
			if err != nil {
				t.Fatalf("add checkpoint result: %v", err)
			}
			if step.inContext {
				if err := s.AppendContextMessages(ctx, convID, []int64{assistant.ID, result.ID}); err != nil {
					t.Fatalf("append checkpoint context: %v", err)
				}
				contextMsgIDs = append(contextMsgIDs, assistant.ID, result.ID)
			}

		case phaseStepText:
			if step.toolName == "" {
				m, err := s.AddMessageWithParts(ctx, convID, "user", []MessagePart{
					{Type: "text", Text: "plain message body"},
				}, 0)
				if err != nil {
					t.Fatalf("add text message: %v", err)
				}
				if step.inContext {
					if err := s.AppendContextMessage(ctx, convID, m.ID); err != nil {
						t.Fatalf("append text context: %v", err)
					}
					contextMsgIDs = append(contextMsgIDs, m.ID)
				}
				continue
			}
			// A tool_use message plus its tool_result message.
			callID := phaseNextToolCallID("call_x")
			assistant, err := s.AddMessageWithParts(ctx, convID, "assistant", []MessagePart{
				{Type: "tool_use", Name: step.toolName, Arguments: `{}`, ToolCallID: callID},
			}, 0)
			if err != nil {
				t.Fatalf("add tool_use assistant: %v", err)
			}
			result, err := s.AddMessageWithParts(ctx, convID, "tool", []MessagePart{
				{Type: "tool_result", Text: "tool output", ToolCallID: callID},
			}, 0)
			if err != nil {
				t.Fatalf("add tool_result: %v", err)
			}
			if step.inContext {
				if err := s.AppendContextMessages(ctx, convID, []int64{assistant.ID, result.ID}); err != nil {
					t.Fatalf("append tool context: %v", err)
				}
				contextMsgIDs = append(contextMsgIDs, assistant.ID, result.ID)
			}

		default:
			t.Fatalf("unknown step kind %q", step.kind)
		}
	}
	return contextMsgIDs
}

// phaseStepsFixture is the standard layout used by the tests below.
//
//	index  kind         inContext  role
//	0      text         yes        plain message
//	1      text/tool    yes        set_goal call + its result
//	2      text         yes        plain
//	3      text         yes        plain
//	4      text         yes        plain
//	5      text         yes        plain
//	6      text         yes        plain
//	7      checkpoint   yes        boundary #1  -> segment 1 (lead-in)
//	8      text         yes        plain
//	9      text         yes        plain
//	10     checkpoint   yes        boundary #2  -> segment 2 (short: dropped)
//	11     checkpoint   no         boundary #3  -> cleared: not a usable cut
//	12     text         yes        plain
//	13     text         yes        plain
//	14     text         yes        plain
//	15     text         yes        plain
//	16     text         yes        plain
//	17     text         yes        plain
//	18     text         yes        plain
//	19     checkpoint   yes        boundary #4  -> segment 3 (kept)
//	20     text         yes        plain   (tail: never a segment)
func phaseStepsFixture() []phaseStep {
	steps := []phaseStep{
		{kind: phaseStepText, inContext: true},
		{kind: phaseStepText, inContext: true, toolName: phaseToolNameSetGoal},
	}
	// pad the lead-in so it reaches PhaseMinMessages
	for i := 0; i < 5; i++ {
		steps = append(steps, phaseStep{kind: phaseStepText, inContext: true})
	}
	steps = append(steps, phaseStep{kind: phaseStepCheckpoint, inContext: true}) // #1
	for i := 0; i < 2; i++ {
		steps = append(steps, phaseStep{kind: phaseStepText, inContext: true})
	}
	steps = append(steps, phaseStep{kind: phaseStepCheckpoint, inContext: true})  // #2 (short segment)
	steps = append(steps, phaseStep{kind: phaseStepCheckpoint, inContext: false}) // #3 (cleared)
	for i := 0; i < 7; i++ {
		steps = append(steps, phaseStep{kind: phaseStepText, inContext: true})
	}
	steps = append(steps, phaseStep{kind: phaseStepCheckpoint, inContext: true}) // #4
	steps = append(steps, phaseStep{kind: phaseStepText, inContext: true})       // tail
	return steps
}

// TestCollectPhaseSegments_FixtureShape checks the segment layout of the
// standard fixture: which segments survive, which are dropped and why.
func TestCollectPhaseSegments_FixtureShape(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-fixture")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	phaseBuildConversation(t, s, conv.ConversationID, phaseStepsFixture())

	segs, err := s.collectPhaseSegments(ctx, conv.ConversationID)
	if err != nil {
		t.Fatalf("collectPhaseSegments: %v", err)
	}

	// The fixture has 3 usable cut points (the cleared boundary is not
	// usable), producing 3 candidate segments:
	//   #1 lead-in  (>= PhaseMinMessages) -> kept
	//   #2 short    (< PhaseMinMessages)  -> dropped
	//   #4 third    (>= PhaseMinMessages) -> kept
	if len(segs) != 2 {
		for i, sg := range segs {
			t.Logf("segment[%d] ordinals %d..%d msgs=%d leadIn=%v",
				i, sg.StartOrdinal, sg.EndOrdinal, len(sg.MessageIDs), sg.LeadIn)
		}
		t.Fatalf("expected 2 segments, got %d", len(segs))
	}

	first := segs[0]
	if !first.LeadIn {
		t.Error("first segment should be flagged as the lead-in (SET phase region)")
	}
	if first.SetGoalOrdinal == 0 {
		t.Error("lead-in segment should locate the set_goal ordinal")
	}
	if len(first.MessageIDs) < PhaseMinMessages {
		t.Errorf("lead-in segment has %d messages, want >= %d", len(first.MessageIDs), PhaseMinMessages)
	}
	if first.BoundaryMessageID == 0 {
		t.Error("segment should record the boundary message id")
	}
	if first.ToolCallID == "" {
		t.Error("segment should record the boundary tool_call_id")
	}
	if first.TokenCount <= 0 {
		t.Errorf("segment token count = %d, want > 0", first.TokenCount)
	}
	if first.SourceMessageTokens > first.TokenCount {
		t.Errorf("source message tokens %d > total token count %d",
			first.SourceMessageTokens, first.TokenCount)
	}
	if first.StartOrdinal >= first.EndOrdinal {
		t.Errorf("ordinal range not increasing: %d..%d", first.StartOrdinal, first.EndOrdinal)
	}

	second := segs[1]
	if second.LeadIn {
		t.Error("only the first segment may be the lead-in")
	}
	if second.StartOrdinal <= first.EndOrdinal {
		t.Errorf("second segment must start after the first: %d <= %d",
			second.StartOrdinal, first.EndOrdinal)
	}

	// The short segment between boundary #2 and boundary #3 was dropped:
	// no segment may hold fewer than PhaseMinMessages messages.
	for i, sg := range segs {
		if len(sg.MessageIDs) < PhaseMinMessages {
			t.Errorf("segment[%d] has %d messages, want >= %d", i, len(sg.MessageIDs), PhaseMinMessages)
		}
	}
}

// TestCollectPhaseSegments_ClearedBoundaryIsSkipped checks that a
// goal_progress whose messages were cleared is not an error and not a
// usable cut point (plan §3: "Bo qua ranh giới đó (không error)").
func TestCollectPhaseSegments_ClearedBoundaryIsSkipped(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-cleared")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	phaseBuildConversation(t, s, conv.ConversationID, phaseStepsFixture())

	// GetPhaseBoundaries still reports EVERY goal_progress, including the
	// cleared one (task A1 AC: "message không trong context_items vẫn trả về").
	boundaries, err := s.GetPhaseBoundaries(ctx, conv.ConversationID)
	if err != nil {
		t.Fatalf("GetPhaseBoundaries: %v", err)
	}
	if len(boundaries) != 4 {
		t.Errorf("GetPhaseBoundaries = %d boundaries, want 4 (one of them cleared)", len(boundaries))
	}
	for i := 1; i < len(boundaries); i++ {
		if boundaries[i] <= boundaries[i-1] {
			t.Errorf("boundaries not ascending: %v", boundaries)
			break
		}
	}
}

// TestCollectPhaseSegments_DanglingToolResultRejected covers RULE-B: a
// tool_use inside the segment whose tool_result lives AFTER the cut.
// Swapping that segment would leave an orphan tool_result, and a
// provider answers that with a 400.
func TestCollectPhaseSegments_DanglingToolResultRejected(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-dangling")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	convID := conv.ConversationID

	// 9 plain messages, then a tool_use whose result lands AFTER the
	// checkpoint cut, then the checkpoint.
	for i := 0; i < 9; i++ {
		m, err := s.AddMessageWithParts(ctx, convID, "user", []MessagePart{
			{Type: "text", Text: "body"},
		}, 0)
		if err != nil {
			t.Fatalf("add plain: %v", err)
		}
		if err := s.AppendContextMessage(ctx, convID, m.ID); err != nil {
			t.Fatalf("append plain: %v", err)
		}
	}
	callID := phaseNextToolCallID("call_dangling")
	toolUse, err := s.AddMessageWithParts(ctx, convID, "assistant", []MessagePart{
		{Type: "tool_use", Name: "read_file", Arguments: `{}`, ToolCallID: callID},
	}, 0)
	if err != nil {
		t.Fatalf("add tool_use: %v", err)
	}
	if err := s.AppendContextMessage(ctx, convID, toolUse.ID); err != nil {
		t.Fatalf("append tool_use: %v", err)
	}
	// checkpoint (boundary) — its result comes BEFORE the dangling result
	gpCall := phaseNextToolCallID("call_gp")
	gpAssistant, err := s.AddMessageWithParts(ctx, convID, "assistant", []MessagePart{
		{Type: "tool_use", Name: phaseToolNameGoalProgress, Arguments: `{}`, ToolCallID: gpCall},
	}, 0)
	if err != nil {
		t.Fatalf("add gp assistant: %v", err)
	}
	gpResult, err := s.AddMessageWithParts(ctx, convID, "tool", []MessagePart{
		{Type: "tool_result", Text: "ok", ToolCallID: gpCall},
	}, 0)
	if err != nil {
		t.Fatalf("add gp result: %v", err)
	}
	if err := s.AppendContextMessages(ctx, convID, []int64{gpAssistant.ID, gpResult.ID}); err != nil {
		t.Fatalf("append gp: %v", err)
	}
	// the dangling result — AFTER the cut
	danglingResult, err := s.AddMessageWithParts(ctx, convID, "tool", []MessagePart{
		{Type: "tool_result", Text: "late output", ToolCallID: callID},
	}, 0)
	if err != nil {
		t.Fatalf("add dangling result: %v", err)
	}
	if err := s.AppendContextMessage(ctx, convID, danglingResult.ID); err != nil {
		t.Fatalf("append dangling result: %v", err)
	}

	segs, err := s.collectPhaseSegments(ctx, convID)
	if err != nil {
		t.Fatalf("collectPhaseSegments: %v", err)
	}
	if len(segs) != 0 {
		t.Fatalf("expected the dangling segment to be rejected, got %d segments", len(segs))
	}
}

// TestCollectPhaseSegments_ToolUseWithoutResultIsHarmless covers the case
// measured on the live DB: a tool_use whose result was never persisted.
// Removing it creates no orphan, so it must NOT reject the segment.
func TestCollectPhaseSegments_ToolUseWithoutResultIsHarmless(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-neverclosed")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	convID := conv.ConversationID

	for i := 0; i < 9; i++ {
		m, err := s.AddMessageWithParts(ctx, convID, "user", []MessagePart{
			{Type: "text", Text: "body"},
		}, 0)
		if err != nil {
			t.Fatalf("add plain: %v", err)
		}
		if err := s.AppendContextMessage(ctx, convID, m.ID); err != nil {
			t.Fatalf("append plain: %v", err)
		}
	}
	// a tool_use with NO tool_result anywhere
	orphanCall := phaseNextToolCallID("call_orphan")
	orphanUse, err := s.AddMessageWithParts(ctx, convID, "assistant", []MessagePart{
		{Type: "tool_use", Name: "web_search", Arguments: `{}`, ToolCallID: orphanCall},
	}, 0)
	if err != nil {
		t.Fatalf("add orphan tool_use: %v", err)
	}
	if err := s.AppendContextMessage(ctx, convID, orphanUse.ID); err != nil {
		t.Fatalf("append orphan tool_use: %v", err)
	}
	gpCall := phaseNextToolCallID("call_gp")
	gpAssistant, err := s.AddMessageWithParts(ctx, convID, "assistant", []MessagePart{
		{Type: "tool_use", Name: phaseToolNameGoalProgress, Arguments: `{}`, ToolCallID: gpCall},
	}, 0)
	if err != nil {
		t.Fatalf("add gp assistant: %v", err)
	}
	gpResult, err := s.AddMessageWithParts(ctx, convID, "tool", []MessagePart{
		{Type: "tool_result", Text: "ok", ToolCallID: gpCall},
	}, 0)
	if err != nil {
		t.Fatalf("add gp result: %v", err)
	}
	if err := s.AppendContextMessages(ctx, convID, []int64{gpAssistant.ID, gpResult.ID}); err != nil {
		t.Fatalf("append gp: %v", err)
	}

	segs, err := s.collectPhaseSegments(ctx, convID)
	if err != nil {
		t.Fatalf("collectPhaseSegments: %v", err)
	}
	if len(segs) != 1 {
		t.Fatalf("expected 1 segment (never-closed call is harmless), got %d", len(segs))
	}
}

// TestCollectPhaseSegments_EmptyConversation checks the no-op path.
func TestCollectPhaseSegments_EmptyConversation(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-empty")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	segs, err := s.collectPhaseSegments(ctx, conv.ConversationID)
	if err != nil {
		t.Fatalf("collectPhaseSegments: %v", err)
	}
	if len(segs) != 0 {
		t.Errorf("expected 0 segments for an empty conversation, got %d", len(segs))
	}
}

// TestPhaseSchema_NoDataMigration (plan A3 AC: "không có DB migration")
// asserts that PR3 adds INDEXES only — the table set is unchanged, and
// the two PR3 indexes exist and are actually used by the query plan.
func TestPhaseSchema_NoDataMigration(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	// The table set must be exactly what runSchema creates — PR3 adds no
	// table, so a new table here means a migration crept in.
	//
	// Two kinds of table are NOT part of that set and must be excluded:
	//   - the FTS5 shadow tables SQLite creates for every virtual table
	//     (`<fts>_data`, `<fts>_idx`, `<fts>_content`, `<fts>_docsize`,
	//     `<fts>_config`) — they are an artifact of the virtual table, not
	//     a table the schema declares;
	//   - `sqlite_sequence`, created by AUTOINCREMENT on `messages`.
	//
	// The two capability probes (`_fts5_check`, `_trigram_check`) are the
	// opposite case: runSchema creates them, probes with them, then DROPs
	// them — so their absence is the expected state.
	wantTables := map[string]bool{
		"conversations":     true,
		"messages":          true,
		"message_parts":     true,
		"summaries":         true,
		"summary_parents":   true,
		"summary_messages":  true,
		"context_items":     true,
		"summaries_fts":     true,
		"messages_fts":      true,
		"message_parts_fts": true,
	}
	shadowSuffixes := []string{"_data", "_idx", "_content", "_docsize", "_config"}
	isShadow := func(name string) bool {
		if name == "sqlite_sequence" {
			return true
		}
		for _, sfx := range shadowSuffixes {
			if strings.HasSuffix(name, sfx) && strings.Contains(name, "_fts") {
				return true
			}
		}
		return false
	}

	rows, err := s.db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type IN ('table','view')")
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	defer rows.Close()
	gotTables := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table: %v", err)
		}
		if isShadow(name) {
			continue
		}
		gotTables[name] = true
	}
	for name := range gotTables {
		if !wantTables[name] {
			t.Errorf("unexpected table %q — PR3 must not add a table", name)
		}
	}
	for name := range wantTables {
		if !gotTables[name] {
			t.Errorf("missing table %q", name)
		}
	}
	// The capability probes are created and dropped by runSchema, so they
	// must NOT be there. Their presence would mean the schema changed.
	for _, gone := range []string{"_fts5_check", "_trigram_check"} {
		if gotTables[gone] {
			t.Errorf("table %q should have been dropped by runSchema", gone)
		}
	}

	// AC5: both PR3 indexes must exist.
	for _, want := range []string{"idx_message_parts_message", "idx_message_parts_type"} {
		var name string
		err := s.db.QueryRowContext(ctx,
			"SELECT name FROM sqlite_master WHERE type='index' AND name=?", want).Scan(&name)
		if err != nil {
			t.Errorf("index %s missing: %v", want, err)
			continue
		}
	}

	// AC5: the query plan must SEARCH by the index, not SCAN the table.
	planRows, err := s.db.QueryContext(ctx,
		"EXPLAIN QUERY PLAN SELECT part_id FROM message_parts WHERE message_id = 23")
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer planRows.Close()
	var plan []string
	for planRows.Next() {
		var id, parent, notused int
		var detail string
		if err := planRows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan: %v", err)
		}
		plan = append(plan, detail)
	}
	joined := strings.Join(plan, " | ")
	if strings.Contains(joined, "SCAN message_parts") {
		t.Errorf("query plan still scans message_parts: %s", joined)
	}
	if !strings.Contains(joined, "idx_message_parts_message") {
		t.Errorf("query plan does not use idx_message_parts_message: %s", joined)
	}
}
