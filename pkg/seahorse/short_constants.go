package seahorse

// Short-term memory configuration constants — all are experience-based defaults.

const (
	// OrdinalStep is the gap between ordinals in context_items.
	// Insert at midpoint; resequence only when precision exhausted.
	OrdinalStep = 100

	// ContextThreshold is the compaction trigger for the context window.
	ContextThreshold float64 = 0.75 // Compact at 75% of context window

	// LeafMinFanout is the fanout parameter.
	LeafMinFanout          int = 8 // Min messages per leaf summary
	CondensedMinFanout     int = 4 // Min summaries per condensed
	CondensedMinFanoutHard int = 2 // Min for forced compaction

	// FreshTailCount is the number of most recent messages protected from
	// compaction — the "fresh tail" that stays in context verbatim.
	FreshTailCount int = 32

	// LeafChunkTokens is the token target.
	LeafChunkTokens  int = 20000 // Max tokens per leaf chunk
	LeafTargetTokens int = 1200  // Target tokens for leaf summaries

	// CondensedTargetTokens is the target tokens for condensed summaries.
	//
	// It was 2000, which was equal to the "condensed chunk" threshold
	// (see selectOldestChunkAtDepth). Measured against production data
	// (2026-12-14, 546 depth-0 leaf summaries in seahorse.db): the average
	// leaf summary is ~605 tokens and the largest is 1262, so a 2000-token
	// threshold needed FOUR contiguous leaf summaries before any condensed
	// summary could be produced. Conversations that only had three (the
	// 1.85M-token conv 18) could never condense at all, and the threshold
	// was effectively "never fire".
	//
	// 600 sits just under the measured average, so two or three real leaf
	// summaries are enough to condense while still giving the summarizer a
	// meaningful chunk to merge.
	CondensedTargetTokens int = 600

	MaxExpandTokens int = 4000 // Token cap for expansion queries

	// MaxCompactIterations caps CompactUntilUnder to prevent infinite loops.
	// Each iteration reduces ~4x tokens via leaf (8:1) or condensed (4:1) compaction.
	// With a 200k token context window and 75% threshold, ~20 iterations is enough
	// for any realistic scenario. If exceeded, the issue is logged as a warning.
	MaxCompactIterations int = 20
)
