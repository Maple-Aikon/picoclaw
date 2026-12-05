package seahorse

// PR3 — goal-phase boundary detection (task A2).
//
// Plan: memory/plan/pr3-goal-phase-boundary-compaction-conflict-audit-design-and-implementation-plan-20261201.md
//   §3   Phase-Boundary Detection
//   §R.3 swap must be by ORDINAL range (not summary_id)
//   §R.4 indexes on message_parts (decision Q1)
//   §R.5 tool-sequence boundary (AC6)
//
// ---------------------------------------------------------------------------
// MEASURED on the live DB (2026-12-04, re-measured 2026-12-05)
// ---------------------------------------------------------------------------
//   - a goal_progress assistant message never carries more than one
//     tool_use part
//   - its tool_result lives in the NEXT message, linked by tool_call_id
//   - that result is always the LAST message of the contiguous
//     tool-role run that follows the boundary
//   - 504 goal_progress calls exist in total; 17 of them have NO
//     tool_result (the LEFT JOIN yields NULL) and 23 of the remaining
//     487 FAILED or granted no budget
//   - 464 calls are real phase boundaries (successful AND extending the
//     iteration cap) — that is the number A4 agrees with
//
// So the cut point is the message holding the tool_result of the
// goal_progress call. No run-extension logic is needed — the run length
// after a boundary is always 1.
//
// The counts above are a snapshot, not a constant: re-measure before
// quoting them (PR3 §R.20.8).
//
// ---------------------------------------------------------------------------
// THE TWO CLOSURE RULES (AC6)
// ---------------------------------------------------------------------------
// Replacing a segment with one summary removes every message of that
// segment from context_items. A provider rejects a history that contains
// a tool_result without its tool_use (or the reverse) with a 400, so a
// segment may only be swapped when removing it cannot create either.
//
//   RULE-B (the dangerous one): a tool_use INSIDE the segment whose
//     tool_result lives OUTSIDE the segment. After the swap that result
//     would be an orphan tool_result.
//
//   RULE-A: a tool_result INSIDE the segment whose tool_use lives outside
//     the segment AND whose tool_use message is still a raw context item.
//     After the swap that call would be an orphan tool_use.
//
// Both rules are checked against the context_items map, not against the
// raw message table: a message that is no longer a context item is not
// part of the rebuilt context, so it cannot become an orphan.
//
// A tool_use with NO tool_result anywhere is harmless — removing it
// creates no orphan. Such calls exist in the live DB and are
// deliberately tolerated here.

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"

	toolshared "github.com/sipeed/picoclaw/pkg/tools/shared"
)

const (
	// phaseItemTypeMessage is the context_items item_type of a raw message.
	phaseItemTypeMessage = "message"

	// phasePartTypeToolUse / phasePartTypeToolResult mirror the
	// message_parts.type values this file cares about.
	phasePartTypeToolUse    = "tool_use"
	phasePartTypeToolResult = "tool_result"

	// phaseToolNameGoalProgress is the tool whose call marks a phase boundary.
	phaseToolNameGoalProgress = "goal_progress"

	// phaseToolNameSetGoal is the tool that opens the OPEN phase.
	phaseToolNameSetGoal = "set_goal"

	// phaseBindChunkSize bounds the number of bind parameters in the
	// IN (...) lookups below. SQLite's default limit for host parameters
	// is 999; staying well below it keeps the query portable.
	phaseBindChunkSize = 200

	// PhaseMinMessages is the minimum number of raw messages a phase
	// segment must hold to be worth summarizing.
	//
	// Plan A2 says to drop shorter segments, and plan C2 gives the
	// matching config knob `PhaseMinMessages` with default 8 (the same
	// value as LeafMinFanout). Plan §R.11 objects that a short phase
	// segment is "legitimate" — but that objection is about compactLeaf's
	// INTERNAL LeafMinFanout guard rejecting the wrong object, not about
	// PR3 having its own threshold. The two agree on the economics: a
	// segment of a few messages cannot pay for a summary (the measured
	// minimum segment is 700 tokens, while LeafTargetTokens is 1200), so
	// the AC14 "summary must be smaller than its source" guard would
	// reject it anyway. Dropping it here is cheaper and clearer.
	PhaseMinMessages int = 8
)

// phaseSegment is one goal-phase segment of a conversation.
//
// A segment is the span of context_items between two consecutive
// goal-phase boundaries. It is the unit PR3 summarizes on its own
// (plan §4) and the unit it swaps out of context_items (plan §R.3).
type phaseSegment struct {
	// StartOrdinal / EndOrdinal are the inclusive context_items ordinal
	// range the segment covers. The swap in P3b is by ORDINAL range
	// (ReplaceContextRangeWithSummary), never by summary_id — the
	// summary_id variant is a silent no-op for message segments
	// (plan §R.3, finding F-A).
	StartOrdinal int
	EndOrdinal   int

	// MessageIDs are the message ids of the segment's raw messages, in
	// ordinal order.
	MessageIDs []int64

	// TokenCount is the total context token_count of every item in the
	// segment's ordinal range — that is what the swap removes from the
	// assembled context.
	TokenCount int

	// SourceMessageTokens is the token_count of the raw messages only.
	// It is the basis for the "summary must be smaller than its source"
	// guard (plan AC14 / AC21): a phase summary may legitimately be
	// larger than a two-message segment, and then the segment must be
	// left alone.
	SourceMessageTokens int

	// BoundaryMessageID is the assistant message that issued the
	// goal_progress call closing this segment.
	BoundaryMessageID int64

	// ToolCallID is the tool_call_id of that goal_progress call.
	ToolCallID string

	// LeadIn marks the segment that precedes the FIRST boundary. Plan
	// §R.3 says the SET phase must NOT be collapsed ("SET phase nhiu
	// iter -> KHONG collapse SET. Chi OPEN segment"). P3b must skip it
	// unless it can trim it to the OPEN part.
	LeadIn bool

	// SetGoalOrdinal is the context_items ordinal of the set_goal
	// tool_use inside this segment, or 0 when the segment holds none.
	// It marks where the SET phase ends and the OPEN phase begins.
	//
	// Measured on the live DB: the set_goal *message* is no longer a
	// context item in 116 of 131 conversations, so this field is
	// frequently 0 and the lead-in has to be left alone.
	SetGoalOrdinal int

	// SummaryItemsInside counts context items of type "summary" that fall
	// inside the segment's ordinal range. Such an item is deleted by an
	// ordinal-range swap, so P3b has to decide what to do with it
	// (measured: 3 of 445 segments on the live DB contain one).
	SummaryItemsInside int
}

// phaseBoundaryCall is one goal_progress tool-call: the assistant message
// that issued it, the tool_call_id linking it to its result, and the
// message that carries that result.
type phaseBoundaryCall struct {
	MessageID       int64
	ToolCallID      string
	ResultMessageID int64
}

// phaseBoundaryResult is one persisted tool_result of a goal_progress call.
type phaseBoundaryResult struct {
	MessageID int64
	Text      string
}

// phaseCtxItem is one row of context_items.
type phaseCtxItem struct {
	Ordinal    int
	ItemType   string
	MessageID  int64
	TokenCount int
}

// phaseToolPart is the subset of message_parts this file needs.
type phaseToolPart struct {
	MessageID  int64
	Type       string
	Name       string
	ToolCallID string
}

// toolCallLoc records where a tool_call_id appears: the message holding
// the tool_use and the message holding the tool_result. Either side is
// zero when that side does not exist.
type toolCallLoc struct {
	CallMessageID   int64
	ResultMessageID int64
}

// phaseBoundaryStats counts what phaseBoundaryCalls saw but did NOT accept.
//
// PR3 §R.23 (F115): the counters used to live only in the plan text, with
// no place to go. This struct is that place, and the callers propagate it
// (or explicitly discard it).
type phaseBoundaryStats struct {
	// TotalCalls = every goal_progress tool_use in the conversation.
	TotalCalls int
	// AcceptedCalls = calls that became boundaries.
	AcceptedCalls int
	// MissingResultCalls = calls whose tool_result was never persisted.
	MissingResultCalls int
	// FailedCalls = calls whose result is not a successful extend.
	FailedCalls int
	// AmbiguousResultRows = tool_result rows of calls that had MORE THAN
	// ONE result inside the same conversation (contradictory ⇒ the call
	// is skipped, never guessed).
	AmbiguousResultRows int
	// LegacyNoticeRows = rows whose text carries a notice OUTSIDE the
	// producer-controlled region (legacy-layout tripwire, F116). This is
	// a CLASSIFIER, not a policy input: see
	// toolshared.HasNoticeOutsideProducerRegion.
	LegacyNoticeRows int
}

// phaseBoundaryCalls returns every goal-phase boundary of a conversation,
// ascending by message id, plus the stats of what it saw.
//
// What counts as a boundary:
//
// A goal phase ends when the agent-side phase resolver flips
// CHECKPOINT -> OPEN, and that happens exactly when a goal_progress call
// SUCCEEDED and extended the iteration cap (A4,
// pkg/agent/turn_state_goal_phase.go). A goal_progress call that failed,
// or that succeeded without granting any budget, leaves the phase alone —
// it is NOT a boundary.
//
// The persisted tool_result text is the source of truth for "did it
// succeed and extend": toolshared.IsGoalProgressPhaseBoundary encodes
// exactly that, and the same constants produce the text
// (pkg/agent/goal/tools.go), so producer and matcher cannot drift.
//
// The result message is resolved by joining on tool_call_id. The join is a
// LEFT JOIN because a boundary whose result was never persisted must NOT
// kill the query: measured on the live DB (2026-12-05), 17 of 504
// goal_progress calls have no tool_result at all. Those rows are simply
// not boundaries — skipped, not an error.
//
// PR3 §R.22.4 (F104): the tool_result side is constrained to the SAME
// conversation as the tool_use. Measured on the live DB: 239 tool_call_ids
// appear in more than one conversation, so an unconstrained join can pair
// a call with a result that belongs to a different conversation.
//
// PR3 §R.22.7 / §R.23 (F115): a call with MORE THAN ONE result inside the
// same conversation is contradictory. Such a call is skipped (never
// guessed) and counted in AmbiguousResultRows.
// phaseBoundaryCallsSQL is the query that finds the goal_progress calls of
// ONE conversation together with their tool_result.
//
// It is a package-level constant so the live-DB harness can EXPLAIN the
// EXACT production statement (PR3 §R.23, F114) instead of a hand-copied
// paraphrase that could drift.
const phaseBoundaryCallsSQL = `SELECT tu.message_id, tu.tool_call_id, tr.message_id, tr.text
		 FROM message_parts tu
		 JOIN messages m ON m.message_id = tu.message_id
		 LEFT JOIN message_parts tr
		       ON tr.tool_call_id = tu.tool_call_id
		      AND tr.type = 'tool_result'
		      AND tr.message_id IN (
		          SELECT mr.message_id FROM messages mr
		          WHERE mr.conversation_id = m.conversation_id
		      )
		 WHERE m.conversation_id = ?
		   AND tu.type = 'tool_use'
		   AND tu.name = 'goal_progress'
		 ORDER BY tu.message_id`

func (s *Store) phaseBoundaryCalls(ctx context.Context, convID int64) ([]phaseBoundaryCall, phaseBoundaryStats, error) {
	rows, err := s.db.QueryContext(ctx, phaseBoundaryCallsSQL, convID)
	if err != nil {
		return nil, phaseBoundaryStats{}, err
	}
	defer rows.Close()

	var stats phaseBoundaryStats
	// One entry per goal_progress call; a call with several results has
	// several rows and is resolved AFTER the loop.
	type callGroup struct {
		msgID      int64
		toolCallID string
		results    []phaseBoundaryResult
	}
	var order []string
	groups := make(map[string]*callGroup)

	for rows.Next() {
		var msgID int64
		var toolCallID sql.NullString
		var resultID sql.NullInt64
		var resultText sql.NullString
		if err := rows.Scan(&msgID, &toolCallID, &resultID, &resultText); err != nil {
			return nil, stats, err
		}
		key := fmt.Sprintf("%d|%s", msgID, toolCallID.String)
		g, ok := groups[key]
		if !ok {
			g = &callGroup{msgID: msgID, toolCallID: toolCallID.String}
			groups[key] = g
			order = append(order, key)
		}
		if !resultID.Valid {
			// No tool_result at all: the call never got a verdict, so it
			// cannot be a boundary. The LEFT JOIN produced NULL, which is
			// not an error.
			continue
		}
		g.results = append(g.results, phaseBoundaryResult{
			MessageID: resultID.Int64,
			Text:      resultText.String,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, stats, err
	}

	var calls []phaseBoundaryCall
	for _, key := range order {
		g := groups[key]
		stats.TotalCalls++
		switch {
		case len(g.results) == 0:
			// The result was never persisted (or lives in another
			// conversation) ⇒ not a boundary.
			stats.MissingResultCalls++
			continue
		case len(g.results) > 1:
			// Contradictory: more than one result for the same call in
			// the same conversation. Skip the call instead of guessing
			// which result is the real one.
			stats.AmbiguousResultRows += len(g.results)
			continue
		}
		text := g.results[0].Text
		// The call failed, or succeeded without extending the cap: the
		// agent-side phase never moved, so this is not a boundary.
		if !toolshared.IsGoalProgressPhaseBoundary(text) {
			stats.FailedCalls++
			continue
		}
		// Tripwire only: the text carries a notice outside the producer
		// region (legacy layout, or an LLM body quoting the notice).
		// It CLASSIFIES the row; it never changes the decision.
		if toolshared.HasNoticeOutsideProducerRegion(text) {
			stats.LegacyNoticeRows++
		}
		stats.AcceptedCalls++
		calls = append(calls, phaseBoundaryCall{
			MessageID:       g.msgID,
			ToolCallID:      g.toolCallID,
			ResultMessageID: g.results[0].MessageID,
		})
	}
	return calls, stats, nil
}

// phaseContextItems returns every context_items row of a conversation,
// ordered by ordinal.
func (s *Store) phaseContextItems(ctx context.Context, convID int64) ([]phaseCtxItem, error) {
	rows, err := s.db.QueryContext(
		ctx,
		`SELECT ordinal, item_type, message_id, token_count
		 FROM context_items
		 WHERE conversation_id = ?
		 ORDER BY ordinal`,
		convID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []phaseCtxItem
	for rows.Next() {
		var it phaseCtxItem
		var msgID sql.NullInt64
		if err := rows.Scan(&it.Ordinal, &it.ItemType, &msgID, &it.TokenCount); err != nil {
			return nil, err
		}
		it.MessageID = msgID.Int64
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// collectPhaseSegments cuts a conversation into goal-phase segments.
//
// The segments are the spans of context_items that lie between two
// consecutive goal-phase boundaries. A boundary is the tool_result of a
// goal_progress call, so the segment that ends there also contains the
// goal_progress assistant message and its result — the pair is closed.
//
// The region AFTER the last boundary is the current phase: it is never
// returned, because it still holds the live turn (plan §R.5: "Tail
// protection: segment cuoi cung (chua turn hien tai) khong duoc
// compact").
//
// Segments shorter than PhaseMinMessages raw messages are dropped:
// summarizing them costs more than it saves.
//
// A segment whose swap could create an orphan tool_use / tool_result is
// dropped as well (see the closure rules at the top of this file).
//
// AC19: this never loads the whole conversation's messages. It reads the
// boundary calls, the context_items map, and the parts of the messages
// that belong to each candidate segment — the number of message_parts
// queries scales with the segment size, not with the history length.
func (s *Store) collectPhaseSegments(ctx context.Context, convID int64) ([]phaseSegment, error) {
	calls, _, err := s.phaseBoundaryCalls(ctx, convID)
	if err != nil {
		return nil, err
	}
	items, err := s.phaseContextItems(ctx, convID)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}

	// message id -> index into items, for raw-message items only.
	itemIndexByMsg := make(map[int64]int, len(items))
	for i, it := range items {
		if it.ItemType == phaseItemTypeMessage && it.MessageID != 0 {
			if _, dup := itemIndexByMsg[it.MessageID]; !dup {
				itemIndexByMsg[it.MessageID] = i
			}
		}
	}

	// Usable cut points: a boundary is usable when its tool_result is
	// still a raw context item. A boundary whose message or result was
	// cleared is skipped — the plan calls that "bo qua, khong loi".
	type phaseCut struct {
		ordinal int
		call    phaseBoundaryCall
	}
	cuts := make([]phaseCut, 0, len(calls))
	for _, c := range calls {
		if c.ResultMessageID == 0 {
			continue
		}
		idx, ok := itemIndexByMsg[c.ResultMessageID]
		if !ok {
			continue
		}
		cuts = append(cuts, phaseCut{ordinal: idx, call: c})
	}
	sort.SliceStable(cuts, func(a, b int) bool { return cuts[a].ordinal < cuts[b].ordinal })

	// Every message id that is currently a raw context item. A tool_use
	// whose message is NOT in this set has already been absorbed by an
	// earlier summary, so a leftover tool_result for it is a pre-existing
	// orphan, not one this swap would create.
	rawContextMsgs := make(map[int64]bool, len(itemIndexByMsg))
	for msgID := range itemIndexByMsg {
		rawContextMsgs[msgID] = true
	}

	var segments []phaseSegment
	prevCut := -1
	for i, c := range cuts {
		segItems := items[prevCut+1 : c.ordinal+1]
		if len(segItems) == 0 {
			prevCut = c.ordinal
			continue
		}
		seg, ok, err := s.buildPhaseSegment(ctx, segItems, c.call, i == 0, rawContextMsgs)
		if err != nil {
			return nil, err
		}
		if ok {
			segments = append(segments, seg)
		}
		// A rejected segment keeps its boundary: the next segment starts
		// after it, so phase alignment is preserved and the rejected
		// messages simply stay in the context untouched (fail-safe, plan
		// R4: "khong bao gio drop segment").
		prevCut = c.ordinal
	}
	return segments, nil
}

// buildPhaseSegment validates one candidate segment and fills it in.
//
// It returns ok=false when the segment must not be swapped: too short, or
// closing it could create an orphan tool_use / tool_result.
func (s *Store) buildPhaseSegment(
	ctx context.Context,
	segItems []phaseCtxItem,
	call phaseBoundaryCall,
	leadIn bool,
	rawContextMsgs map[int64]bool,
) (phaseSegment, bool, error) {
	seg := phaseSegment{
		StartOrdinal:      segItems[0].Ordinal,
		EndOrdinal:        segItems[len(segItems)-1].Ordinal,
		BoundaryMessageID: call.MessageID,
		ToolCallID:        call.ToolCallID,
		LeadIn:            leadIn,
	}

	// Collect the raw messages of the segment and their token cost.
	msgIDs := make([]int64, 0, len(segItems))
	msgOrdinal := make(map[int64]int, len(segItems))
	for _, it := range segItems {
		seg.TokenCount += it.TokenCount
		switch it.ItemType {
		case phaseItemTypeMessage:
			if it.MessageID == 0 {
				continue
			}
			seg.SourceMessageTokens += it.TokenCount
			if _, dup := msgOrdinal[it.MessageID]; !dup {
				msgOrdinal[it.MessageID] = it.Ordinal
				msgIDs = append(msgIDs, it.MessageID)
			}
		default:
			// A summary item inside the range would be deleted by an
			// ordinal-range swap. P3b has to account for it.
			seg.SummaryItemsInside++
		}
	}
	seg.MessageIDs = msgIDs

	if len(msgIDs) < PhaseMinMessages {
		return seg, false, nil
	}

	// Parts of the segment's messages only — not the whole history (AC19).
	parts, err := s.phaseToolPartsForMessages(ctx, msgIDs)
	if err != nil {
		return seg, false, err
	}

	// Where does each tool_call_id live, inside and outside the segment?
	loc, err := s.phaseToolCallLocations(ctx, parts)
	if err != nil {
		return seg, false, err
	}

	inSeg := make(map[int64]bool, len(msgIDs))
	for _, id := range msgIDs {
		inSeg[id] = true
	}

	// RULE-B: a tool_use inside the segment whose tool_result lives
	// outside it. Removing the segment would orphan that result.
	for _, p := range parts {
		if p.Type != phasePartTypeToolUse || p.ToolCallID == "" {
			continue
		}
		l := loc[p.ToolCallID]
		if l.ResultMessageID == 0 {
			// Never closed anywhere: removing the call creates no orphan.
			continue
		}
		if !inSeg[l.ResultMessageID] {
			return seg, false, nil
		}
	}

	// RULE-A: a tool_result inside the segment whose tool_use lives
	// outside it and is still a raw context item.
	for _, p := range parts {
		if p.Type != phasePartTypeToolResult || p.ToolCallID == "" {
			continue
		}
		l := loc[p.ToolCallID]
		if l.CallMessageID == 0 {
			// No matching call recorded at all — nothing to orphan.
			continue
		}
		if inSeg[l.CallMessageID] {
			continue
		}
		if rawContextMsgs[l.CallMessageID] {
			// The call is still a raw context item: removing its result
			// would leave a tool_use without a tool_result.
			return seg, false, nil
		}
	}

	// Locate the set_goal call that opens the OPEN phase, if any.
	for _, p := range parts {
		if p.Type == phasePartTypeToolUse && p.Name == phaseToolNameSetGoal {
			if ord, ok := msgOrdinal[p.MessageID]; ok {
				if seg.SetGoalOrdinal == 0 || ord < seg.SetGoalOrdinal {
					seg.SetGoalOrdinal = ord
				}
			}
		}
	}

	return seg, true, nil
}

// phaseToolPartsForMessages returns the tool_use / tool_result parts of
// the given messages.
//
// The messages are queried in chunks so the number of bind parameters
// stays bounded. The query is driven by the segment's own messages, so
// its cost scales with the segment size (AC19).
func (s *Store) phaseToolPartsForMessages(ctx context.Context, msgIDs []int64) ([]phaseToolPart, error) {
	var parts []phaseToolPart
	for start := 0; start < len(msgIDs); start += phaseBindChunkSize {
		end := start + phaseBindChunkSize
		if end > len(msgIDs) {
			end = len(msgIDs)
		}
		chunk := msgIDs[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		q := `SELECT message_id, type, name, tool_call_id
		      FROM message_parts
		      WHERE message_id IN (` + placeholders(len(chunk)) + `)
		        AND type IN ('tool_use', 'tool_result')
		      ORDER BY message_id, part_id`
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var p phaseToolPart
			var name, toolCallID sql.NullString
			if err := rows.Scan(&p.MessageID, &p.Type, &name, &toolCallID); err != nil {
				rows.Close()
				return nil, err
			}
			p.Name = name.String
			p.ToolCallID = toolCallID.String
			parts = append(parts, p)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return parts, nil
}

// phaseToolCallLocations resolves, for every tool_call_id touched by the
// segment, where its tool_use and its tool_result live.
//
// The lookup is by tool_call_id, so it is bounded by the number of calls
// inside the segment — not by the length of the conversation.
func (s *Store) phaseToolCallLocations(ctx context.Context, parts []phaseToolPart) (map[string]toolCallLoc, error) {
	ids := make([]string, 0, len(parts))
	seen := make(map[string]bool)
	for _, p := range parts {
		if p.ToolCallID == "" || seen[p.ToolCallID] {
			continue
		}
		seen[p.ToolCallID] = true
		ids = append(ids, p.ToolCallID)
	}
	loc := make(map[string]toolCallLoc, len(ids))
	if len(ids) == 0 {
		return loc, nil
	}
	sort.Strings(ids)

	for start := 0; start < len(ids); start += phaseBindChunkSize {
		end := start + phaseBindChunkSize
		if end > len(ids) {
			end = len(ids)
		}
		chunk := ids[start:end]
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		q := `SELECT tool_call_id, message_id, type
		      FROM message_parts
		      WHERE tool_call_id IN (` + placeholders(len(chunk)) + `)
		        AND type IN ('tool_use', 'tool_result')`
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var tcid string
			var msgID int64
			var typ string
			if err := rows.Scan(&tcid, &msgID, &typ); err != nil {
				rows.Close()
				return nil, err
			}
			l := loc[tcid]
			switch typ {
			case phasePartTypeToolUse:
				l.CallMessageID = msgID
			case phasePartTypeToolResult:
				l.ResultMessageID = msgID
			}
			loc[tcid] = l
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return loc, nil
}

// placeholders returns "?, ?, ?" for n bind parameters.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}
