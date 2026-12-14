package seahorse

import (
	"context"
	"errors"
	"testing"
)

// --- Quota-exhaustion resilience (2026-12-14) ---
//
// On 2026-12-14 the leaf summarizer died outright on the provider quota
// window: 6 of 9 leaf compactions failed with "rate limited (429)". A
// single quota failure must not abort compaction, because the deterministic
// truncation is always available and always produces a usable summary.

func TestGenerateLeafSummaryFallsBackToTruncationOnQuotaExhausted(t *testing.T) {
	quotaComplete := func(ctx context.Context, prompt string, opts CompleteOptions) (string, error) {
		return "", errors.New(
			`rate limited (429): {"type":"error","error":{"type":"rate_limit_error",` +
				`"message":"Token Plan usage limit reached"}}`,
		)
	}

	s := openTestStore(t)
	ce, _ := newTestCompactionEngineWithStore(s, quotaComplete)

	msgs := []Message{
		{Role: "user", Content: "hello world", TokenCount: 10},
		{Role: "assistant", Content: "response", TokenCount: 10},
	}

	content, err := ce.generateLeafSummary(context.Background(), msgs, "")
	if err != nil {
		t.Fatalf("generateLeafSummary must survive a quota failure: %v", err)
	}
	if content == "" {
		t.Error("expected non-empty summary content from the deterministic fallback")
	}
	if !contains(content, "Truncated from 2 messages") {
		t.Errorf("expected deterministic truncation marker, got %q", content)
	}
}

func TestGenerateLeafSummaryStillFailsOnNonQuotaError(t *testing.T) {
	// A genuine failure (bad request, bad model, ...) must NOT be
	// silently swallowed into a truncated summary: it has to stay
	// visible so the caller can report it.
	badRequestComplete := func(ctx context.Context, prompt string, opts CompleteOptions) (string, error) {
		return "", errors.New("invalid request format: messages must not be empty")
	}

	s := openTestStore(t)
	ce, _ := newTestCompactionEngineWithStore(s, badRequestComplete)

	msgs := []Message{
		{Role: "user", Content: "hello world", TokenCount: 10},
	}

	_, err := ce.generateLeafSummary(context.Background(), msgs, "")
	if err == nil {
		t.Fatal("expected a non-quota error to propagate")
	}
}

func TestGenerateCondensedSummaryFallsBackToTruncationOnQuotaExhausted(t *testing.T) {
	quotaComplete := func(ctx context.Context, prompt string, opts CompleteOptions) (string, error) {
		return "", errors.New("rate limited (429): Token Plan usage limit reached")
	}

	s := openTestStore(t)
	ce, _ := newTestCompactionEngineWithStore(s, quotaComplete)

	summaries := []Summary{
		{SummaryID: "sum_a", Content: "first summary text", TokenCount: 50},
		{SummaryID: "sum_b", Content: "second summary text", TokenCount: 50},
	}

	content, err := ce.generateCondensedSummary(context.Background(), summaries)
	if err != nil {
		t.Fatalf("generateCondensedSummary must survive a quota failure: %v", err)
	}
	if content == "" {
		t.Error("expected non-empty content from the deterministic fallback")
	}
	if !contains(content, "Condensed from 2 summaries") {
		t.Errorf("expected deterministic condensation marker, got %q", content)
	}
}

func TestQuotaExhaustedClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"rate limit 429", errors.New("rate limited (429): Token Plan usage limit reached"), true},
		{"quota exceeded", errors.New("exceeded your current quota"), true},
		{"billing 402", errors.New("402 payment required"), true},
		{"insufficient credits", errors.New("insufficient credits"), true},
		{"bad request", errors.New("invalid request format"), false},
		{"auth", errors.New("invalid api key"), false},
		{"network", errors.New("connection reset by peer"), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := quotaExhausted(tc.err); got != tc.want {
				t.Errorf("quotaExhausted(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
