package seahorse

// PR3 §R.22.2 (F102) — the idempotency API + SummaryKindPhase tests live in
// their OWN file.
//
// Why: §R.21.10 splits the work into commits, and each commit must build
// and pass its own tests. These three tests reference SummaryID and
// SummaryKindPhase, which are introduced by the idempotency commit. While
// they sat in short_phase_compaction_test.go, the matcher commit could not
// compile on its own — the failure mode F102 found.
//
// PR3 §R.23 (F118) — the phase round-trip now pins Depth == 1, which is
// what AC3 requires. The previous version wrote depth 0 and asserted only
// the kind, so it normalized a phase-summary shape P3b must not use and
// could not falsify an implementation that cannot persist the depth.

import (
	"context"
	"testing"
)

// TestCreateSummary_IdempotentWithExplicitSummaryID covers AC "idempotency
// API": CreateSummary with an explicit SummaryID must be idempotent — a
// second call with the same id returns the SAME summary and does not
// create a second row.
//
// P3b needs this: the phase summary id is derived from the segment's
// message-id range, so re-running the compaction over the same range must
// be a no-op instead of inserting a duplicate.
//
// The depth stays 0 here on purpose: this case is about IDEMPOTENCY, not
// about the phase shape (that is the round-trip test below).
func TestCreateSummary_IdempotentWithExplicitSummaryID(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-idem")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}

	input := CreateSummaryInput{
		ConversationID: conv.ConversationID,
		Kind:           SummaryKindPhase,
		Depth:          0,
		Content:        "phase summary body",
		TokenCount:     7,
		SummaryID:      "phase_0123456789abcdef",
	}

	first, err := s.CreateSummary(ctx, input)
	if err != nil {
		t.Fatalf("CreateSummary (1st): %v", err)
	}
	if first.SummaryID != input.SummaryID {
		t.Fatalf("summary id = %q, want %q", first.SummaryID, input.SummaryID)
	}

	second, err := s.CreateSummary(ctx, input)
	if err != nil {
		t.Fatalf("CreateSummary (2nd, idempotent): %v", err)
	}
	if second.SummaryID != first.SummaryID {
		t.Errorf("2nd call returned summary id %q, want %q", second.SummaryID, first.SummaryID)
	}
	if second.ConversationID != first.ConversationID {
		t.Errorf("2nd call returned conversation %d, want %d", second.ConversationID, first.ConversationID)
	}

	var count int
	if err := s.db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM summaries WHERE summary_id = ?", input.SummaryID).Scan(&count); err != nil {
		t.Fatalf("count summaries: %v", err)
	}
	if count != 1 {
		t.Errorf("summary rows for id %q = %d, want 1", input.SummaryID, count)
	}
}

// TestCreateSummary_SummaryIDConflictAcrossConversations covers the guard:
// an explicit SummaryID that already belongs to ANOTHER conversation is a
// conflict, not a silent reuse. Returning the other conversation's summary
// would attach a phase summary to the wrong conversation.
func TestCreateSummary_SummaryIDConflictAcrossConversations(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	convA, err := s.GetOrCreateConversation(ctx, "agent:phase-conflict-a")
	if err != nil {
		t.Fatalf("GetOrCreateConversation a: %v", err)
	}
	convB, err := s.GetOrCreateConversation(ctx, "agent:phase-conflict-b")
	if err != nil {
		t.Fatalf("GetOrCreateConversation b: %v", err)
	}

	const id = "phase_conflict_id"
	if _, err := s.CreateSummary(ctx, CreateSummaryInput{
		ConversationID: convA.ConversationID,
		Kind:           SummaryKindPhase,
		Content:        "belongs to A",
		SummaryID:      id,
	}); err != nil {
		t.Fatalf("CreateSummary (A): %v", err)
	}

	if _, err := s.CreateSummary(ctx, CreateSummaryInput{
		ConversationID: convB.ConversationID,
		Kind:           SummaryKindPhase,
		Content:        "belongs to B",
		SummaryID:      id,
	}); err == nil {
		t.Fatal("expected an error when reusing a summary id across conversations")
	}
}

// TestSummaryKindPhase_RoundTrip covers AC "SummaryKindPhase": the new kind
// AND the phase depth must survive a write/read cycle through the store.
//
// PR3 §R.23 (F118): Depth is 1 for a phase summary (AC3). The previous
// version omitted Depth (⇒ depth 0) and asserted only the kind.
func TestSummaryKindPhase_RoundTrip(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()
	conv, err := s.GetOrCreateConversation(ctx, "agent:phase-kind")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}

	created, err := s.CreateSummary(ctx, CreateSummaryInput{
		ConversationID: conv.ConversationID,
		Kind:           SummaryKindPhase,
		Depth:          1,
		Content:        "kind round trip",
		SummaryID:      "phase_kind_id",
	})
	if err != nil {
		t.Fatalf("CreateSummary: %v", err)
	}

	loaded, err := s.GetSummary(ctx, created.SummaryID)
	if err != nil {
		t.Fatalf("GetSummary: %v", err)
	}
	if loaded.Kind != SummaryKindPhase {
		t.Errorf("kind = %q, want %q", loaded.Kind, SummaryKindPhase)
	}
	if loaded.Depth != 1 {
		t.Errorf("depth = %d, want 1 (AC3: a phase summary sits at depth 1)", loaded.Depth)
	}
}
