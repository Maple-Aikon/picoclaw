package seahorse

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/tokenizer"
)

// =============================================================================
// PR1 — compaction-safe history (Plan A, decision (iii))
//
// Design source: memory/plan/tool-call-intent-field-grounding-token-economics-and-compaction-safe-history-design-20261201.md
// section P, acceptance criteria AC1–AC14 (section P.7).
//
// The change has three parts:
//
//  1. The raw tool arguments are removed from `messages.content` — the text
//     the provider receives — and indexed separately in `message_parts_fts`.
//  2. The renderer is split in two: site 1 (the stored text) has NO
//     arguments, sites 2 and 3 (the summary source) DO have them.
//  3. `messages.token_count` is recomputed for NEW rows from the rehydrated
//     form, so the assembler's budget math matches what is actually sent.
//
// These tests assert the CONTRACT of each part. They are deliberately
// written so that a regression in one part cannot be masked by the others:
// every assertion checks the specific surface it belongs to.
// =============================================================================

// pr1PreRender replicates the PRE-PR1 renderer, where the raw tool arguments
// were rendered INTO the content. It is used to measure the delta PR1 makes.
func pr1PreRender(parts []MessagePart) string {
	var b strings.Builder
	for i, p := range parts {
		if i > 0 {
			b.WriteString("\n")
		}
		switch p.Type {
		case "text":
			b.WriteString(p.Text)
		case "tool_use":
			if p.Arguments != "" && p.Arguments != "{}" {
				fmt.Fprintf(&b, "⚙️ Action: called tool %q with arguments: %s", p.Name, p.Arguments)
			} else {
				fmt.Fprintf(&b, "⚙️ Action: called tool %q", p.Name)
			}
		case "tool_result":
			fmt.Fprintf(&b, "↳ Result: %s", p.Text)
		case "media":
			fmt.Fprintf(&b, "📎 Media: %s (%s)", p.MediaURI, p.MimeType)
		}
	}
	return b.String()
}

// pr1ProviderCost is the token cost the PROVIDER sees for a message:
// the content it reads plus the structured tool calls it receives.
func pr1ProviderCost(content string, parts []MessagePart) int {
	pm := providers.Message{Role: "assistant", Content: content}
	for _, p := range parts {
		if p.Type == "tool_use" {
			pm.ToolCalls = append(pm.ToolCalls, providers.ToolCall{
				ID:       p.ToolCallID,
				Type:     "function",
				Function: &providers.FunctionCall{Name: p.Name, Arguments: p.Arguments},
			})
		}
	}
	return tokenizer.EstimateMessageTokens(pm)
}

const pr1Narrative = "I will inspect the workspace and then report what I found."

const pr1LargeArgs = `{"command":"grep -rn TODO . /home/maple/.picoclaw/workspace/sources/picoclaw","path":"/home/maple/.picoclaw/workspace/sources/picoclaw/pkg"}`

// -----------------------------------------------------------------------------
// AC1 — the narrative survives store → assemble.
// -----------------------------------------------------------------------------

func TestPR1_AC1_NarrativeSurvivesStoreToAssemble(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	conv, err := s.GetOrCreateConversation(ctx, "pr1:ac1")
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	convID := conv.ConversationID

	msg, err := s.AddMessageWithParts(ctx, convID, "assistant", []MessagePart{
		{Type: "text", Text: pr1Narrative},
		{Type: "tool_use", Name: "exec", Arguments: pr1LargeArgs, ToolCallID: "tc_1"},
	}, 0)
	if err != nil {
		t.Fatalf("AddMessageWithParts: %v", err)
	}
	if err := s.AppendContextMessages(ctx, convID, []int64{msg.ID}); err != nil {
		t.Fatalf("AppendContextMessages: %v", err)
	}

	a := &Assembler{store: s, config: Config{ContextThreshold: ContextThreshold, FreshTailCount: 32}}
	result, err := a.Assemble(ctx, convID, AssembleInput{Budget: 10000})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if len(result.Messages) != 1 {
		t.Fatalf("Messages = %d, want 1", len(result.Messages))
	}
	if !contains(result.Messages[0].Content, pr1Narrative) {
		t.Errorf("assembled content lost the narrative.\ngot:\n%s", result.Messages[0].Content)
	}
}

// -----------------------------------------------------------------------------
// AC2 — the three render sites have three different contracts.
//
// This is the assertion that keeps the two renderers from being merged
// again: site 1 must NOT carry the arguments, sites 2 and 3 MUST.
// -----------------------------------------------------------------------------

func TestPR1_AC2_RenderSiteContracts(t *testing.T) {
	parts := []MessagePart{
		{Type: "text", Text: pr1Narrative},
		{Type: "tool_use", Name: "exec", Arguments: pr1LargeArgs, ToolCallID: "tc_1"},
	}
	messages := []Message{
		{ID: 1, Role: "assistant", Parts: parts},
	}

	// The argument payload that must NOT appear in site 1, and MUST appear
	// in sites 2 and 3.
	const argNeedle = "grep -rn TODO"

	cases := []struct {
		site     string
		rendered string
		wantArgs bool
	}{
		{"site 1 (stored text)", partsToReadableContent(parts), false},
		{"site 2 (summary source)", formatMessagesForSummary(messages), true},
		{"site 3 (truncation fallback)", truncateSummary(messages), true},
	}

	for _, c := range cases {
		t.Run(c.site, func(t *testing.T) {
			hasArgs := contains(c.rendered, argNeedle)
			if hasArgs != c.wantArgs {
				t.Errorf("%s: arguments present = %v, want %v.\nrendered:\n%s",
					c.site, hasArgs, c.wantArgs, c.rendered)
			}
		})
	}

	// The narrative is part of every site's contract.
	for _, c := range cases {
		if !contains(c.rendered, pr1Narrative) {
			t.Errorf("%s: missing the narrative.\nrendered:\n%s", c.site, c.rendered)
		}
	}
}

// -----------------------------------------------------------------------------
// AC3 — the arguments are sent ONCE, not twice.
//
// Before PR1 the arguments were in the content AND in the structured tool
// calls. Now they are only in the tool calls.
// -----------------------------------------------------------------------------

func TestPR1_AC3_ArgumentsSentOnce(t *testing.T) {
	parts := []MessagePart{
		{Type: "text", Text: pr1Narrative},
		{Type: "tool_use", Name: "exec", Arguments: pr1LargeArgs, ToolCallID: "tc_1"},
	}

	content := partsToReadableContent(parts)
	if contains(content, "grep -rn TODO") {
		t.Errorf("site 1 content still carries the raw arguments:\n%s", content)
	}

	// The structured channel still has them — that is where they must be.
	pm := providers.Message{Role: "assistant", Content: content}
	for _, p := range parts {
		if p.Type == "tool_use" {
			pm.ToolCalls = append(pm.ToolCalls, providers.ToolCall{
				ID:       p.ToolCallID,
				Type:     "function",
				Function: &providers.FunctionCall{Name: p.Name, Arguments: p.Arguments},
			})
		}
	}
	if len(pm.ToolCalls) != 1 {
		t.Fatalf("ToolCalls = %d, want 1", len(pm.ToolCalls))
	}
	if pm.ToolCalls[0].Function.Arguments != pr1LargeArgs {
		t.Errorf("tool call arguments = %q, want the original payload", pm.ToolCalls[0].Function.Arguments)
	}
}

// -----------------------------------------------------------------------------
// AC4 — the token count is recomputed for NEW rows, and the sign of the
// change depends on the fixture.
//
// Scope note: only NEW rows are recomputed. Historical rows keep the count
// they were written with; PR1 does not backfill them.
// -----------------------------------------------------------------------------

func TestPR1_AC4_TokenCountRecomputedPerFixture(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	conv, err := s.GetOrCreateConversation(ctx, "pr1:ac4")
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	convID := conv.ConversationID

	cases := []struct {
		name       string
		args       string
		wantStrict bool // the new cost must be strictly lower
	}{
		{"large arguments", pr1LargeArgs, true},
		{"small arguments", `{"intent":"check the workspace layout"}`, true},
		{"empty arguments", `{}`, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			parts := []MessagePart{
				{Type: "text", Text: pr1Narrative},
				{Type: "tool_use", Name: "exec", Arguments: c.args, ToolCallID: "tc_1"},
			}

			// The count the caller would have passed under the old code.
			oldCost := pr1ProviderCost(pr1PreRender(parts), parts)

			msg, err := s.AddMessageWithParts(ctx, convID, "assistant", parts, oldCost)
			if err != nil {
				t.Fatalf("AddMessageWithParts: %v", err)
			}

			stored, err := s.GetMessageByID(ctx, msg.ID)
			if err != nil {
				t.Fatalf("GetMessageByID: %v", err)
			}

			// The stored count must be the recomputed one, not the one the
			// caller passed in.
			expected := EstimateMessageTokens(Message{
				Role:    "assistant",
				Content: stored.Content,
				Parts:   stored.Parts,
			})
			if stored.TokenCount != expected {
				t.Errorf("stored token_count = %d, want the recomputed %d", stored.TokenCount, expected)
			}

			// And the recomputed count must equal what the provider sees.
			providerCost := pr1ProviderCost(stored.Content, stored.Parts)
			if stored.TokenCount != providerCost {
				t.Errorf("stored token_count = %d, provider cost = %d — they must match",
					stored.TokenCount, providerCost)
			}

			// The sign of the change, measured against the old behaviour.
			if c.wantStrict {
				if stored.TokenCount >= oldCost {
					t.Errorf("token count did not drop: old %d → new %d", oldCost, stored.TokenCount)
				}
			} else if stored.TokenCount > oldCost {
				t.Errorf("token count grew: old %d → new %d", oldCost, stored.TokenCount)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// AC5 — the assembler sees the recomputed count.
//
// The context item resolves its count from `messages.token_count`, so the
// budget math moves with the recomputation.
// -----------------------------------------------------------------------------

func TestPR1_AC5_AssemblerSeesRecomputedCount(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	conv, err := s.GetOrCreateConversation(ctx, "pr1:ac5")
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	convID := conv.ConversationID

	parts := []MessagePart{
		{Type: "text", Text: pr1Narrative},
		{Type: "tool_use", Name: "exec", Arguments: pr1LargeArgs, ToolCallID: "tc_1"},
	}
	// A deliberately wrong count, as the pre-PR1 code would have computed
	// it (content with the arguments, counted twice).
	bogus := 9999

	msg, err := s.AddMessageWithParts(ctx, convID, "assistant", parts, bogus)
	if err != nil {
		t.Fatalf("AddMessageWithParts: %v", err)
	}
	if err := s.AppendContextMessages(ctx, convID, []int64{msg.ID}); err != nil {
		t.Fatalf("AppendContextMessages: %v", err)
	}

	items, err := s.GetContextItems(ctx, convID)
	if err != nil {
		t.Fatalf("GetContextItems: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("context items = %d, want 1", len(items))
	}
	if items[0].TokenCount != msg.TokenCount {
		t.Errorf("context item token_count = %d, want the stored message count %d",
			items[0].TokenCount, msg.TokenCount)
	}
	if items[0].TokenCount == bogus {
		t.Errorf("context item token_count = %d — the caller's count was not recomputed", bogus)
	}

	a := &Assembler{store: s, config: Config{ContextThreshold: ContextThreshold, FreshTailCount: 32}}
	result, err := a.Assemble(ctx, convID, AssembleInput{Budget: 10000})
	if err != nil {
		t.Fatalf("Assemble: %v", err)
	}
	if len(result.Messages) != 1 {
		t.Fatalf("Messages = %d, want 1", len(result.Messages))
	}
	if result.Messages[0].TokenCount != msg.TokenCount {
		t.Errorf("assembled token count = %d, want %d",
			result.Messages[0].TokenCount, msg.TokenCount)
	}
}

// -----------------------------------------------------------------------------
// AC6 — the FTS index reads the arguments, not the content.
//
// The negative half matters as much as the positive half: it proves the
// search no longer depends on `messages.content`.
// -----------------------------------------------------------------------------

func TestPR1_AC6_FTSSearchesArgumentsNotContent(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	conv, err := s.GetOrCreateConversation(ctx, "pr1:ac6")
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	convID := conv.ConversationID

	msg, err := s.AddMessageWithParts(ctx, convID, "assistant", []MessagePart{
		{Type: "text", Text: pr1Narrative},
		{Type: "tool_use", Name: "exec", Arguments: pr1LargeArgs, ToolCallID: "tc_1"},
	}, 0)
	if err != nil {
		t.Fatalf("AddMessageWithParts: %v", err)
	}

	stored, err := s.GetMessageByID(ctx, msg.ID)
	if err != nil {
		t.Fatalf("GetMessageByID: %v", err)
	}

	// NEGATIVE: the content no longer carries the arguments.
	if contains(stored.Content, "grep -rn TODO") {
		t.Errorf("messages.content still carries the raw arguments:\n%s", stored.Content)
	}

	// POSITIVE: the search still finds the message.
	results, err := s.SearchMessages(ctx, SearchInput{Pattern: "grep", ConversationID: convID})
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	found := false
	for _, r := range results {
		if r.MessageID == msg.ID {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("search for the tool argument did not find the message; results: %+v", results)
	}

	// The arguments are still stored — the FTS index reads them from
	// message_parts, so the payload was not lost, only moved.
	if len(stored.Parts) != 2 {
		t.Fatalf("parts = %d, want 2", len(stored.Parts))
	}
	if stored.Parts[1].Arguments != pr1LargeArgs {
		t.Errorf("stored arguments = %q, want the original payload", stored.Parts[1].Arguments)
	}
}

// -----------------------------------------------------------------------------
// AC7 — the pre-existing assertions still hold.
//
// The two summary-site assertions (site 2 and site 3) stay green because
// those contracts keep the arguments. The FTS assertion is updated on
// purpose: the search now goes through message_parts_fts.
// -----------------------------------------------------------------------------

func TestPR1_AC7_SummarySitesKeepArguments(t *testing.T) {
	messages := []Message{
		{ID: 1, Role: "user", Content: "hello world"},
		{
			ID:   2,
			Role: "assistant",
			Parts: []MessagePart{
				{Type: "text", Text: "I will run a command"},
				{Type: "tool_use", Name: "bash", Arguments: `{"command":"ls -la"}`, ToolCallID: "call_1"},
			},
		},
	}

	summarySource := formatMessagesForSummary(messages)
	if !contains(summarySource, "ls -la") {
		t.Errorf("site 2 lost the tool arguments:\n%s", summarySource)
	}
	if !contains(summarySource, "bash") {
		t.Errorf("site 2 lost the tool name:\n%s", summarySource)
	}

	truncated := truncateSummary(messages)
	if !contains(truncated, "ls -la") {
		t.Errorf("site 3 lost the tool arguments:\n%s", truncated)
	}
}

// -----------------------------------------------------------------------------
// AC8 — the round trip: store → read back → the parts are intact.
// -----------------------------------------------------------------------------

func TestPR1_AC8_RoundTripKeepsNarrativeAndParts(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	conv, err := s.GetOrCreateConversation(ctx, "pr1:ac8")
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	convID := conv.ConversationID

	if _, err := s.AddMessageWithParts(ctx, convID, "assistant", []MessagePart{
		{Type: "text", Text: pr1Narrative},
		{Type: "tool_use", Name: "exec", Arguments: pr1LargeArgs, ToolCallID: "tc_1"},
	}, 0); err != nil {
		t.Fatalf("AddMessageWithParts: %v", err)
	}

	msgs, err := s.GetMessages(ctx, convID, 0, 0)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	if len(msgs) != 1 {
		t.Fatalf("messages = %d, want 1", len(msgs))
	}
	m := msgs[0]

	if !contains(m.Content, pr1Narrative) {
		t.Errorf("round trip lost the narrative:\n%s", m.Content)
	}
	if len(m.Parts) != 2 {
		t.Fatalf("parts = %d, want 2", len(m.Parts))
	}
	if m.Parts[0].Type != "text" || m.Parts[0].Text != pr1Narrative {
		t.Errorf("part 0 = %+v, want the narrative text", m.Parts[0])
	}
	if m.Parts[1].Type != "tool_use" || m.Parts[1].Arguments != pr1LargeArgs {
		t.Errorf("part 1 = %+v, want the tool call with its arguments", m.Parts[1])
	}
}

// -----------------------------------------------------------------------------
// AC9 — no backfill.
//
// PR1 must not rewrite any existing row. The test simulates the upgrade:
// a database that already holds rows, then the new schema is applied.
// Every pre-existing row must be byte-identical afterwards.
// -----------------------------------------------------------------------------

func TestPR1_AC9_NoBackfillRewritesExistingRows(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	conv, err := s.GetOrCreateConversation(ctx, "pr1:ac9")
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	convID := conv.ConversationID

	// A pre-existing message, written the way the OLD code wrote it:
	// the arguments rendered INTO the content.
	oldContent := fmt.Sprintf("⚙️ Action: called tool %q with arguments: %s", "exec", pr1LargeArgs)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO messages (conversation_id, role, content, model_name, reasoning_content, token_count, created_at)
		 VALUES (?, 'assistant', ?, 'old-model', 'old reasoning', 12345, '2026-01-01 00:00:00')`,
		convID, oldContent); err != nil {
		t.Fatalf("insert legacy message: %v", err)
	}

	var (
		beforeCount   int
		beforeContent string
		beforeTokens  int
	)
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM messages").Scan(&beforeCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if err := s.db.QueryRowContext(ctx,
		"SELECT content, token_count FROM messages WHERE conversation_id = ?", convID).
		Scan(&beforeContent, &beforeTokens); err != nil {
		t.Fatalf("read legacy message: %v", err)
	}

	// Apply the new schema again, exactly as an upgrade would.
	if err := runSchema(s.db); err != nil {
		t.Fatalf("runSchema: %v", err)
	}

	var (
		afterCount   int
		afterContent string
		afterTokens  int
	)
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM messages").Scan(&afterCount); err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if err := s.db.QueryRowContext(ctx,
		"SELECT content, token_count FROM messages WHERE conversation_id = ?", convID).
		Scan(&afterContent, &afterTokens); err != nil {
		t.Fatalf("read legacy message: %v", err)
	}

	if afterCount != beforeCount {
		t.Errorf("message count changed: %d → %d", beforeCount, afterCount)
	}
	if afterContent != beforeContent {
		t.Errorf("pre-existing content was rewritten.\nbefore:\n%s\nafter:\n%s", beforeContent, afterContent)
	}
	if afterTokens != beforeTokens {
		t.Errorf("pre-existing token_count was rewritten: %d → %d", beforeTokens, afterTokens)
	}
}

// -----------------------------------------------------------------------------
// AC10 — the search finds PRE-EXISTING rows.
//
// This is the property that makes decision (iii) work without a backfill:
// the arguments of an old message live in `message_parts.arguments`, and the
// new index covers them.
//
// The test simulates the upgrade: the FTS table and its triggers are
// dropped (the pre-PR1 state), the legacy rows are written, and then the
// new schema is applied.
// -----------------------------------------------------------------------------

func TestPR1_AC10_SearchFindsPreExistingRows(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	conv, err := s.GetOrCreateConversation(ctx, "pr1:ac10")
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	convID := conv.ConversationID

	// Roll the database back to the pre-PR1 state.
	for _, stmt := range []string{
		`DROP TRIGGER IF EXISTS message_parts_ai`,
		`DROP TRIGGER IF EXISTS message_parts_ad`,
		`DROP TRIGGER IF EXISTS message_parts_au`,
		`DROP TABLE IF EXISTS message_parts_fts`,
	} {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("rollback %q: %v", stmt, err)
		}
	}

	// A legacy message: the arguments are in the content AND in the parts.
	oldContent := fmt.Sprintf("⚙️ Action: called tool %q with arguments: %s", "exec", pr1LargeArgs)
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO messages (conversation_id, role, content, model_name, reasoning_content, token_count, created_at)
		 VALUES (?, 'assistant', ?, 'old-model', '', 500, '2026-01-01 00:00:00')`,
		convID, oldContent)
	if err != nil {
		t.Fatalf("insert legacy message: %v", err)
	}
	msgID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("last insert id: %v", err)
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO message_parts (message_id, type, text, name, arguments, tool_call_id, media_uri, mime_type, ordinal)
		 VALUES (?, 'tool_use', '', 'exec', ?, 'tc_legacy', '', '', 0)`,
		msgID, pr1LargeArgs); err != nil {
		t.Fatalf("insert legacy part: %v", err)
	}

	// Apply the new schema — the upgrade path.
	if err := runSchema(s.db); err != nil {
		t.Fatalf("runSchema: %v", err)
	}

	results, err := s.SearchMessages(ctx, SearchInput{Pattern: "grep", ConversationID: convID})
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	found := false
	for _, r := range results {
		if r.MessageID == msgID {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("the pre-existing message was not found by the argument search; results: %+v", results)
	}
}

// -----------------------------------------------------------------------------
// AC11 — the rows that have no message_parts.
//
// Measured on the live database (2026-12-02): 12 851 messages carry the
// old "called tool ... with arguments: {...}" render, and exactly ONE of
// them has no row in message_parts.
//
// That row is still searchable, because PR1 does not rewrite old content:
// its arguments remain in `messages.content` and therefore in `messages_fts`.
// The union in searchMessagesFTS covers both routes.
//
// The test pins that property, so a future change that DOES rewrite old
// content would have to update this test deliberately.
// -----------------------------------------------------------------------------

func TestPR1_AC11_RowWithoutPartsRemainsSearchable(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	conv, err := s.GetOrCreateConversation(ctx, "pr1:ac11")
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	convID := conv.ConversationID

	// A legacy message with the arguments in the content and NO part row.
	oldContent := fmt.Sprintf("⚙️ Action: called tool %q with arguments: %s", "exec", pr1LargeArgs)
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO messages (conversation_id, role, content, model_name, reasoning_content, token_count, created_at)
		 VALUES (?, 'assistant', ?, 'old-model', '', 500, '2026-01-01 00:00:00')`,
		convID, oldContent)
	if err != nil {
		t.Fatalf("insert legacy message: %v", err)
	}
	msgID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("last insert id: %v", err)
	}

	var partCount int
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM message_parts WHERE message_id = ?", msgID).Scan(&partCount); err != nil {
		t.Fatalf("count parts: %v", err)
	}
	if partCount != 0 {
		t.Fatalf("fixture precondition failed: parts = %d, want 0", partCount)
	}

	results, err := s.SearchMessages(ctx, SearchInput{Pattern: "grep", ConversationID: convID})
	if err != nil {
		t.Fatalf("SearchMessages: %v", err)
	}
	found := false
	for _, r := range results {
		if r.MessageID == msgID {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("a message without parts lost its searchability; results: %+v", results)
	}
}

// -----------------------------------------------------------------------------
// AC12 — the token saving is real in the provider request.
//
// The saving must show up in what the provider is actually asked to read:
// the content plus the structured tool calls.
// -----------------------------------------------------------------------------

func TestPR1_AC12_TokenSavingInProviderRequest(t *testing.T) {
	parts := []MessagePart{
		{Type: "text", Text: pr1Narrative},
		{Type: "tool_use", Name: "exec", Arguments: pr1LargeArgs, ToolCallID: "tc_1"},
	}

	before := pr1ProviderCost(pr1PreRender(parts), parts)
	after := pr1ProviderCost(partsToReadableContent(parts), parts)

	if after >= before {
		t.Errorf("provider cost did not drop: %d → %d", before, after)
	}
	t.Logf("provider cost %d → %d (%d tokens, %.1f%%)", before, after, before-after,
		100*float64(before-after)/float64(before))
}

// -----------------------------------------------------------------------------
// AC13 — the flip is controlled.
//
// A "flip" is a case where the new cost is not lower than the old one.
//
// Measured behaviour (2026-12-02): with the `Intent:` line, a flip needs
// arguments whose JSON envelope is shorter than the line that replaces it.
// The envelope `{"intent":"..."}` is always 12 characters longer than the
// intent it carries, and the `Intent: ` prefix costs 8, so the arguments
// route is always shorter by 18 characters.
//
// The assertion therefore pins the direction, not just the absence of a
// regression: the large-argument fixture must drop strictly, and the small
// fixtures must never grow.
// -----------------------------------------------------------------------------

func TestPR1_AC13_FlipRateControlled(t *testing.T) {
	cases := []struct {
		name string
		args string
	}{
		{"large arguments", pr1LargeArgs},
		{"small arguments", `{"intent":"check the workspace layout"}`},
		{"empty arguments", `{}`},
		{"no arguments", ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			parts := []MessagePart{
				{Type: "text", Text: pr1Narrative},
				{Type: "tool_use", Name: "exec", Arguments: c.args, ToolCallID: "tc_1"},
			}
			before := pr1ProviderCost(pr1PreRender(parts), parts)
			after := pr1ProviderCost(partsToReadableContent(parts), parts)

			if after > before {
				t.Errorf("FLIP: cost grew %d → %d for %q", before, after, c.args)
			}
		})
	}
}

// -----------------------------------------------------------------------------
// AC14 — two content formats coexist.
//
// Historical rows keep the old format, new rows use the new one. Both must
// assemble without a parse error.
// -----------------------------------------------------------------------------

func TestPR1_AC14_TwoHistoryFormatsCoexist(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	conv, err := s.GetOrCreateConversation(ctx, "pr1:ac14")
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	convID := conv.ConversationID

	// A row in the NEW format (stored through the parts path).
	newMsg, err := s.AddMessageWithParts(ctx, convID, "assistant", []MessagePart{
		{Type: "text", Text: pr1Narrative},
		{Type: "tool_use", Name: "exec", Arguments: pr1LargeArgs, ToolCallID: "tc_1"},
	}, 0)
	if err != nil {
		t.Fatalf("AddMessageWithParts: %v", err)
	}

	// A row in the OLD format (the bracketed pseudo-syntax).
	oldContent := `[tool_use: exec, args: {"command":"legacy call"}]`
	oldMsg, err := s.AddMessage(ctx, convID, "assistant", oldContent, 42)
	if err != nil {
		t.Fatalf("AddMessage: %v", err)
	}

	if err := s.AppendContextMessages(ctx, convID, []int64{newMsg.ID, oldMsg.ID}); err != nil {
		t.Fatalf("AppendContextMessages: %v", err)
	}

	a := &Assembler{store: s, config: Config{ContextThreshold: ContextThreshold, FreshTailCount: 32}}
	result, err := a.Assemble(ctx, convID, AssembleInput{Budget: 10000})
	if err != nil {
		t.Fatalf("Assemble with mixed formats: %v", err)
	}
	if len(result.Messages) != 2 {
		t.Fatalf("Messages = %d, want 2", len(result.Messages))
	}

	seenNew := false
	seenOld := false
	for _, m := range result.Messages {
		if m.ID == newMsg.ID {
			seenNew = true
			if !contains(m.Content, pr1Narrative) {
				t.Errorf("the new-format row lost its narrative:\n%s", m.Content)
			}
		}
		if m.ID == oldMsg.ID {
			seenOld = true
			if !contains(m.Content, "legacy call") {
				t.Errorf("the old-format row was altered:\n%s", m.Content)
			}
		}
	}
	if !seenNew || !seenOld {
		t.Errorf("assembled messages: new=%v old=%v, want both", seenNew, seenOld)
	}
}

// -----------------------------------------------------------------------------
// The `Intent:` line itself.
// -----------------------------------------------------------------------------

func TestPR1_IntentLineIsRenderedAndCapped(t *testing.T) {
	t.Run("intent is rendered", func(t *testing.T) {
		out := partsToReadableContent([]MessagePart{
			{Type: "tool_use", Name: "exec", Arguments: `{"intent":"check the workspace layout"}`, ToolCallID: "tc_1"},
		})
		if !contains(out, "Intent: check the workspace layout") {
			t.Errorf("missing the Intent line:\n%s", out)
		}
	})

	t.Run("no intent means no line", func(t *testing.T) {
		out := partsToReadableContent([]MessagePart{
			{Type: "tool_use", Name: "exec", Arguments: `{"command":"ls"}`, ToolCallID: "tc_1"},
		})
		if contains(out, "Intent:") {
			t.Errorf("unexpected Intent line:\n%s", out)
		}
	})

	t.Run("invalid json is ignored", func(t *testing.T) {
		out := partsToReadableContent([]MessagePart{
			{Type: "tool_use", Name: "exec", Arguments: `not json at all`, ToolCallID: "tc_1"},
		})
		if contains(out, "Intent:") {
			t.Errorf("unexpected Intent line for invalid json:\n%s", out)
		}
		if contains(out, "not json at all") {
			t.Errorf("the raw arguments leaked into the content:\n%s", out)
		}
	})

	t.Run("the intent is capped", func(t *testing.T) {
		long := strings.Repeat("x", maxIntentLineLength+50)
		out := partsToReadableContent([]MessagePart{
			{Type: "tool_use", Name: "exec", Arguments: fmt.Sprintf(`{"intent":%q}`, long), ToolCallID: "tc_1"},
		})
		if !contains(out, "Intent: "+strings.Repeat("x", maxIntentLineLength)) {
			t.Errorf("the intent was not capped at %d characters:\n%s", maxIntentLineLength, out)
		}
		if contains(out, strings.Repeat("x", maxIntentLineLength+1)) {
			t.Errorf("the intent exceeded the cap:\n%s", out)
		}
	})
}
