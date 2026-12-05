package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/providers"
)

// cooldownErrWith builds a typed cooldown-exhausted error out of the given
// attempts. It is the test-side mirror of what pkg/providers returns when
// every fallback candidate was skipped.
func cooldownErrWith(attempts ...providers.FallbackAttempt) *providers.CooldownExhaustedError {
	return providers.NewCooldownExhaustedError(attempts)
}

func standardAttempt(provider, model, key string, remaining time.Duration) providers.FallbackAttempt {
	return providers.FallbackAttempt{
		Provider:          provider,
		Model:             model,
		IdentityKey:       key,
		Skipped:           true,
		Reason:            providers.FailoverRateLimit,
		CooldownState:     providers.CooldownStateStandard,
		CooldownRemaining: remaining,
	}
}

func billingAttempt(provider, model, key string, remaining time.Duration) providers.FallbackAttempt {
	return providers.FallbackAttempt{
		Provider:          provider,
		Model:             model,
		IdentityKey:       key,
		Skipped:           true,
		Reason:            providers.FailoverRateLimit,
		CooldownState:     providers.CooldownStateBilling,
		CooldownRemaining: remaining,
	}
}

// assertCooldownWaitApprox compares a measured cooldown wait with the
// expected one, allowing a small tolerance.
//
// The CooldownTracker measures against the wall clock, so a "60s" cooldown
// carries a few microseconds of drift by the time it is observed. An exact
// equality assert would be flaky; a tolerance keeps the test deterministic
// while still pinning the value.
func assertCooldownWaitApprox(t *testing.T, got, want time.Duration) {
	t.Helper()
	const tolerance = 50 * time.Millisecond
	if diff := got - want; diff > tolerance || diff < -tolerance {
		t.Errorf("wait = %v, want ~%v (tolerance %v)", got, want, tolerance)
	}
}

// TestCooldownAwareWait_ShortestWaitableCandidateIsSelected verifies that the
// wait is sized for the candidate with the SHORTEST waitable standard
// cooldown, and that a billing-blocked candidate never displaces it.
func TestCooldownAwareWait_ShortestWaitableCandidateIsSelected(t *testing.T) {
	err := cooldownErrWith(
		billingAttempt("anthropic", "claude-opus", "anthropic/claude-opus", 5*time.Hour),
		standardAttempt("openai", "gpt-4", "openai/gpt-4", 25*time.Minute),
		standardAttempt("google", "gemini", "google/gemini", 60*time.Second),
	)

	st := &cooldownWaitState{}
	wait, key, ok := cooldownAwareWait(context.Background(), err, st)
	if !ok {
		t.Fatal("expected a waitable cooldown")
	}
	if key != "google/gemini" {
		t.Errorf("candidate key = %q, want google/gemini (shortest waitable)", key)
	}
	want := 60*time.Second + cooldownGracePeriod
	if wait != want {
		t.Errorf("wait = %v, want %v (remaining + grace)", wait, want)
	}
}

// TestCooldownAwareWait_TieBreakKeepsFirstCandidate verifies the tie-break:
// two candidates with the SAME remaining time must resolve to the FIRST one
// in attempt order, deterministically.
func TestCooldownAwareWait_TieBreakKeepsFirstCandidate(t *testing.T) {
	err := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", time.Minute),
		standardAttempt("google", "gemini", "google/gemini", time.Minute),
	)

	st := &cooldownWaitState{}
	_, key, ok := cooldownAwareWait(context.Background(), err, st)
	if !ok {
		t.Fatal("expected a waitable cooldown")
	}
	if key != "openai/gpt-4" {
		t.Errorf("candidate key = %q, want openai/gpt-4 (first on tie)", key)
	}
}

// TestCooldownAwareWait_BillingOnlyIsNeverWaited verifies that a billing
// disable is NEVER waited on: it fails fast instead of sleeping for hours.
func TestCooldownAwareWait_BillingOnlyIsNeverWaited(t *testing.T) {
	err := cooldownErrWith(
		billingAttempt("anthropic", "claude-opus", "anthropic/claude-opus", 5*time.Hour),
		billingAttempt("openai", "gpt-4", "openai/gpt-4", 10*time.Hour),
	)

	st := &cooldownWaitState{}
	wait, key, ok := cooldownAwareWait(context.Background(), err, st)
	if ok {
		t.Errorf("billing-only cooldown must not be waitable (wait=%v key=%q)", wait, key)
	}
	if wait != 0 || key != "" {
		t.Errorf("wait = %v, key = %q, want 0 and empty", wait, key)
	}
	if st.waits != 0 {
		t.Errorf("state.waits = %d, want 0 (no wait was performed)", st.waits)
	}
}

// TestCooldownAwareWait_MixedBillingAndStandardWaitsTheStandard verifies that
// a billing-blocked candidate does not prevent a waitable standard cooldown
// from being waited on, and that the SHORTEST standard one wins even when a
// billing candidate is present.
func TestCooldownAwareWait_MixedBillingAndStandardWaitsTheStandard(t *testing.T) {
	err := cooldownErrWith(
		billingAttempt("anthropic", "claude-opus", "anthropic/claude-opus", 5*time.Hour),
		standardAttempt("openai", "gpt-4", "openai/gpt-4", 5*time.Minute),
	)

	st := &cooldownWaitState{}
	wait, key, ok := cooldownAwareWait(context.Background(), err, st)
	if !ok {
		t.Fatal("expected a waitable cooldown")
	}
	if key != "openai/gpt-4" {
		t.Errorf("candidate key = %q, want openai/gpt-4", key)
	}
	if want := 5*time.Minute + cooldownGracePeriod; wait != want {
		t.Errorf("wait = %v, want %v", wait, want)
	}
}

// TestCooldownAwareWait_NonCooldownErrorIsNotWaitable verifies that an
// ordinary provider error is never treated as a cooldown.
func TestCooldownAwareWait_NonCooldownErrorIsNotWaitable(t *testing.T) {
	st := &cooldownWaitState{}
	wait, key, ok := cooldownAwareWait(context.Background(), errors.New("rate limit exceeded"), st)
	if ok {
		t.Error("a real provider error must not be treated as a cooldown wait")
	}
	if wait != 0 || key != "" {
		t.Errorf("wait = %v, key = %q, want 0 and empty", wait, key)
	}
}

// TestCooldownAwareWait_NilErrorIsNotWaitable guards the nil-error path.
func TestCooldownAwareWait_NilErrorIsNotWaitable(t *testing.T) {
	st := &cooldownWaitState{}
	if _, _, ok := cooldownAwareWait(context.Background(), nil, st); ok {
		t.Error("nil error must not be waitable")
	}
}

// TestCooldownAwareWait_CooldownLongerThanCeilingIsRefused verifies that a
// cooldown longer than the 30-minute ceiling is REFUSED, not truncated.
//
// The wait covers the cooldown expiry PLUS the grace, and a partial wait
// would re-enter the very same all-skipped state - so a cooldown that does
// not fit the ceiling fails fast with the typed error instead.
func TestCooldownAwareWait_CooldownLongerThanCeilingIsRefused(t *testing.T) {
	err := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", time.Hour),
	)

	st := &cooldownWaitState{}
	wait, _, ok := cooldownAwareWait(context.Background(), err, st)
	if ok {
		t.Errorf("wait = %v: a 1h cooldown + grace must not fit the 30m ceiling", wait)
	}
	if wait != 0 {
		t.Errorf("wait = %v, want 0", wait)
	}
}

// TestCooldownAwareWait_CooldownThatFitsTheCeilingIsAllowed verifies the
// positive side of the ceiling: the 25-minute cooldown tier (the largest
// standard tier that still fits) IS allowed.
func TestCooldownAwareWait_CooldownThatFitsTheCeilingIsAllowed(t *testing.T) {
	err := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", 25*time.Minute),
	)

	st := &cooldownWaitState{}
	wait, _, ok := cooldownAwareWait(context.Background(), err, st)
	if !ok {
		t.Fatal("expected the 25m cooldown to be waitable")
	}
	if want := 25*time.Minute + cooldownGracePeriod; wait != want {
		t.Errorf("wait = %v, want %v", wait, want)
	}
}

// TestCooldownAwareWait_CeilingIsCumulativeNotPerWait verifies D5: the
// 30-minute ceiling is the TOTAL wait of the turn, not a per-wait
// allowance. Two waits of 20 minutes each must not be allowed.
func TestCooldownAwareWait_CeilingIsCumulativeNotPerWait(t *testing.T) {
	err := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", 20*time.Minute),
	)

	st := &cooldownWaitState{}
	wait, _, ok := cooldownAwareWait(context.Background(), err, st)
	if !ok {
		t.Fatal("expected the first wait to be allowed")
	}
	if wait != 20*time.Minute+cooldownGracePeriod {
		t.Fatalf("wait = %v, want %v", wait, 20*time.Minute+cooldownGracePeriod)
	}
	st.waits++
	st.waited += wait

	// The remaining ceiling budget is 10m - 2s, so a second 20-minute wait
	// must be refused even though it is below the per-wait ceiling.
	wait2, _, ok2 := cooldownAwareWait(context.Background(), err, st)
	if ok2 {
		t.Errorf("second wait of %v must be refused: the ceiling is cumulative", wait2)
	}
	if wait2 != 0 {
		t.Errorf("wait = %v, want 0", wait2)
	}
}

// TestCooldownAwareWait_DeadlineCapsTheWait verifies that the turn's own
// deadline caps the wait.
func TestCooldownAwareWait_DeadlineCapsTheWait(t *testing.T) {
	err := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", time.Hour),
	)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	st := &cooldownWaitState{}
	wait, _, ok := cooldownAwareWait(ctx, err, st)
	if ok {
		t.Errorf("wait = %v: a 1h cooldown + grace must not fit a 10m deadline", wait)
	}
	if wait != 0 {
		t.Errorf("wait = %v, want 0", wait)
	}
}

// TestCooldownAwareWait_GraceMustFitTheBudget verifies D7: the grace period
// is part of the wait, so a cooldown that expires just before the deadline
// is refused rather than partially waited.
func TestCooldownAwareWait_GraceMustFitTheBudget(t *testing.T) {
	// Deadline is 61s away; the cooldown expires in 60s and the grace adds
	// 2s => 62s total, which does NOT fit.
	ctx, cancel := context.WithTimeout(context.Background(), 61*time.Second)
	defer cancel()

	err := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", 60*time.Second),
	)

	st := &cooldownWaitState{}
	wait, _, ok := cooldownAwareWait(ctx, err, st)
	if ok {
		t.Errorf("wait = %v: the grace must be inside the deadline budget", wait)
	}
	if wait != 0 {
		t.Errorf("wait = %v, want 0", wait)
	}
}

// TestCooldownAwareWait_GraceFitsWithSlack verifies the positive side of the
// grace rule: a cooldown that expires with enough room left for the grace
// IS allowed.
//
// The deadline carries a 3s slack on purpose. An "exactly at the boundary"
// deadline would be flaky, because the deadline clock advances between the
// call and the measurement.
func TestCooldownAwareWait_GraceFitsWithSlack(t *testing.T) {
	// Deadline is 65s away; the cooldown expires in 60s and the grace adds
	// 2s => 62s total, which fits with 3s to spare.
	ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
	defer cancel()

	err := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", 60*time.Second),
	)

	st := &cooldownWaitState{}
	wait, _, ok := cooldownAwareWait(ctx, err, st)
	if !ok {
		t.Fatal("expected the wait to fit")
	}
	if want := 60*time.Second + cooldownGracePeriod; wait != want {
		t.Errorf("wait = %v, want %v", wait, want)
	}
}

// TestCooldownAwareWait_BudgetExhaustedRefusesFurtherWaits verifies that the
// cooldown wait budget is at most 2 waits per turn.
func TestCooldownAwareWait_BudgetExhaustedRefusesFurtherWaits(t *testing.T) {
	err := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", time.Minute),
	)

	st := &cooldownWaitState{}
	for i := 0; i < cooldownWaitBudget; i++ {
		wait, _, ok := cooldownAwareWait(context.Background(), err, st)
		if !ok {
			t.Fatalf("wait %d was refused", i)
		}
		st.waits++
		st.waited += wait
	}

	wait, _, ok := cooldownAwareWait(context.Background(), err, st)
	if ok {
		t.Errorf("wait %v must be refused: the cooldown budget is exhausted", wait)
	}
	if wait != 0 {
		t.Errorf("wait = %v, want 0", wait)
	}
}

// TestCooldownAwareWait_ExpiredCooldownIsNotWaitable verifies that a
// candidate whose cooldown has already expired is not waited on (there is
// nothing to wait for).
func TestCooldownAwareWait_ExpiredCooldownIsNotWaitable(t *testing.T) {
	err := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", 0),
	)

	st := &cooldownWaitState{}
	if _, _, ok := cooldownAwareWait(context.Background(), err, st); ok {
		t.Error("an expired cooldown must not be waited on")
	}
}

// TestRetryCounterAfterCooldownWait verifies the counter arithmetic that
// keeps a cooldown wait from consuming a transient attempt slot.
func TestRetryCounterAfterCooldownWait(t *testing.T) {
	for _, c := range []struct{ in, want int }{{0, -1}, {1, 0}, {2, 1}} {
		if got := retryCounterAfterCooldownWait(c.in); got != c.want {
			t.Errorf("retryCounterAfterCooldownWait(%d) = %d, want %d", c.in, got, c.want)
		}
	}
}

// TestCooldownWaitDoesNotConsumeTransientRetrySlot models the real retry
// loop shape and proves that N cooldown waits leave the transient attempt
// budget at maxRetries+1.
//
// The model below mirrors the production loop EXACTLY:
//
//	for retry := 0; retry <= maxRetries; retry++ {
//	    if cooldown {
//	        retry = retryCounterAfterCooldownWait(retry)
//	        continue
//	    }
//	    // LLM call
//	}
//
// The post-statement `retry++` lives OUTSIDE the body, so a `continue`
// still runs it. That is precisely why the counter must be decremented
// inside the body.
//
// This is the kill-test for the "two naive cooldown waits leave 1 LLM call
// and silently disable the generic transient retry" defect.
func TestCooldownWaitDoesNotConsumeTransientRetrySlot(t *testing.T) {
	const maxRetries = 2

	for _, cooldownWaits := range []int{0, 1, 2} {
		waits := 0
		transientAttempts := 0
		for retry := 0; retry <= maxRetries; retry++ {
			if waits < cooldownWaits {
				waits++
				retry = retryCounterAfterCooldownWait(retry)
				continue
			}
			transientAttempts++
		}
		if transientAttempts != maxRetries+1 {
			t.Errorf("cooldownWaits=%d: transientAttempts = %d, want %d",
				cooldownWaits, transientAttempts, maxRetries+1)
		}
	}
}

// TestCooldownWaitNaiveContinueConsumesTransientSlot is the CONTROL: it
// proves the defect the counter fix repairs is real, so the test above is
// not vacuous.
//
// A naive `continue` (no counter adjustment) makes each cooldown wait
// consume a transient attempt slot, and two cooldown waits leave the turn
// with a single LLM call and NO generic transient retry at all.
func TestCooldownWaitNaiveContinueConsumesTransientSlot(t *testing.T) {
	const maxRetries = 2

	waits := 0
	transientAttempts := 0
	for retry := 0; retry <= maxRetries; retry++ {
		if waits < 2 {
			waits++
			continue // naive: no counter adjustment
		}
		transientAttempts++
	}
	if transientAttempts >= maxRetries+1 {
		t.Errorf("naive continue: transientAttempts = %d, want < %d - the defect the fix repairs must be real",
			transientAttempts, maxRetries+1)
	}
	if transientAttempts != 1 {
		t.Errorf("naive continue: transientAttempts = %d, want exactly 1", transientAttempts)
	}
}

// TestTransientLLMRetryReason_CooldownIsNotTransient verifies that the typed
// cooldown error is NOT classified as transient by the generic path. The
// generic backoff (2s/4s) can never outlast a 60s cooldown, so the cooldown
// branch must own this error.
func TestTransientLLMRetryReason_CooldownIsNotTransient(t *testing.T) {
	err := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", time.Minute),
	)

	reason, transient := transientLLMRetryReason(err)
	if transient {
		t.Errorf("cooldown error classified as transient (reason=%q): it must be owned by the cooldown wait", reason)
	}
	if reason != "" {
		t.Errorf("reason = %q, want empty", reason)
	}
}

// TestTransientLLMRetryReason_CooldownBillingIsNotTransient verifies the same
// for a billing-only set (which fails fast).
func TestTransientLLMRetryReason_CooldownBillingIsNotTransient(t *testing.T) {
	err := cooldownErrWith(
		billingAttempt("openai", "gpt-4", "openai/gpt-4", 5*time.Hour),
	)

	if reason, transient := transientLLMRetryReason(err); transient {
		t.Errorf("billing cooldown classified as transient (reason=%q)", reason)
	}
}

// TestTransientLLMRetryReason_OrdinaryErrorsStillTransient guards the
// existing behaviour: the cooldown guard must not disable the generic
// transient classification.
func TestTransientLLMRetryReason_OrdinaryErrorsStillTransient(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"deadline exceeded", context.DeadlineExceeded},
		{"connection reset", errors.New("connection reset by peer")},
		{"timeout text", errors.New("request timed out")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, transient := transientLLMRetryReason(tc.err); !transient {
				t.Error("expected the error to still be classified as transient")
			}
		})
	}
}

// TestCooldownWaitAbortedError_PreservesBothErrors verifies that an aborted
// cooldown wait keeps BOTH the interruption (errors.Is) and the typed
// cooldown error (errors.As) reachable.
func TestCooldownWaitAbortedError_PreservesBothErrors(t *testing.T) {
	cooldownErr := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", time.Minute),
	)
	wrapped := &cooldownWaitAbortedError{
		waitErr:     context.Canceled,
		cooldownErr: cooldownErr,
	}

	if !errors.Is(wrapped, context.Canceled) {
		t.Error("errors.Is(wrapped, context.Canceled) must be true")
	}
	var ce *providers.CooldownExhaustedError
	if !errors.As(wrapped, &ce) {
		t.Error("errors.As(wrapped, &CooldownExhaustedError) must be true")
	}
	if ce == nil || len(ce.Attempts) != 1 {
		t.Fatalf("typed error was not preserved: %+v", ce)
	}
	if !strings.Contains(wrapped.Error(), "cooldown wait aborted") {
		t.Errorf("error text = %q, want it to mention the abort", wrapped.Error())
	}
}

// TestCooldownWaitAbortedError_WrappedCooldownStillVisibleThroughUnwrap
// verifies that the aborted error also survives when the caller inspects the
// underlying fallback aggregate error.
func TestCooldownWaitAbortedError_WrappedCooldownStillVisibleThroughUnwrap(t *testing.T) {
	cooldownErr := cooldownErrWith(
		standardAttempt("openai", "gpt-4", "openai/gpt-4", time.Minute),
	)
	wrapped := &cooldownWaitAbortedError{
		waitErr:     context.DeadlineExceeded,
		cooldownErr: cooldownErr,
	}
	var exhausted *providers.FallbackExhaustedError
	if !errors.As(wrapped, &exhausted) {
		t.Error("the aggregate fallback error must remain reachable")
	}
}

// TestCooldownAwareWait_AllSkippedCandidatesFromFallbackChain is an
// END-TO-END deterministic check against the real fallback chain: every
// candidate is put in a standard cooldown, the chain returns the typed
// cooldown error, and the wait picks the shortest waitable candidate.
func TestCooldownAwareWait_AllSkippedCandidatesFromFallbackChain(t *testing.T) {
	tracker := providers.NewCooldownTracker()
	chain := providers.NewFallbackChain(tracker, nil)

	candidates := []providers.FallbackCandidate{
		{Provider: "openai", Model: "gpt-4", IdentityKey: "openai/gpt-4"},
		{Provider: "google", Model: "gemini", IdentityKey: "google/gemini"},
	}
	// One failure each puts both candidates in the standard cooldown
	// (1st tier = 60s).
	for _, c := range candidates {
		tracker.MarkFailure(c.IdentityKey, providers.FailoverRateLimit)
	}

	_, err := chain.ExecuteCandidate(
		context.Background(),
		candidates,
		func(ctx context.Context, c providers.FallbackCandidate) (*providers.LLMResponse, error) {
			return nil, fmt.Errorf("must not be called")
		},
	)
	if err == nil {
		t.Fatal("expected an error when every candidate is in cooldown")
	}

	var ce *providers.CooldownExhaustedError
	if !errors.As(err, &ce) {
		t.Fatalf("expected a typed cooldown error, got %T: %v", err, err)
	}
	if len(ce.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2", len(ce.Attempts))
	}
	for _, a := range ce.Attempts {
		if a.CooldownState != providers.CooldownStateStandard {
			t.Errorf("attempt %s state = %q, want standard", a.IdentityKey, a.CooldownState)
		}
		if a.CooldownRemaining <= 0 {
			t.Errorf("attempt %s remaining = %v, want > 0", a.IdentityKey, a.CooldownRemaining)
		}
	}

	st := &cooldownWaitState{}
	wait, key, ok := cooldownAwareWait(context.Background(), err, st)
	if !ok {
		t.Fatal("expected the fallback chain's cooldown error to be waitable")
	}
	if key == "" {
		t.Error("candidate key must not be empty")
	}
	// Both candidates are in the 1st tier (60s) => the wait is 60s + grace.
	// The tracker measures against the wall clock, so the remaining time
	// carries a few microseconds of drift: compare with a tolerance.
	assertCooldownWaitApprox(t, wait, 60*time.Second+cooldownGracePeriod)
}

// TestCooldownAwareWait_BillingCandidateNeverDisplacesShorterStandard is the
// end-to-end variant of the same property, using the real tracker: a billing
// disable (5h) on one candidate and a standard cooldown (60s) on another.
func TestCooldownAwareWait_BillingCandidateNeverDisplacesShorterStandard(t *testing.T) {
	tracker := providers.NewCooldownTracker()
	chain := providers.NewFallbackChain(tracker, nil)

	candidates := []providers.FallbackCandidate{
		{Provider: "anthropic", Model: "claude-opus", IdentityKey: "anthropic/claude-opus"},
		{Provider: "openai", Model: "gpt-4", IdentityKey: "openai/gpt-4"},
	}
	tracker.MarkFailure("anthropic/claude-opus", providers.FailoverBilling)
	tracker.MarkFailure("openai/gpt-4", providers.FailoverRateLimit)

	_, err := chain.ExecuteCandidate(
		context.Background(),
		candidates,
		func(ctx context.Context, c providers.FallbackCandidate) (*providers.LLMResponse, error) {
			return nil, fmt.Errorf("must not be called")
		},
	)

	st := &cooldownWaitState{}
	wait, key, ok := cooldownAwareWait(context.Background(), err, st)
	if !ok {
		t.Fatal("expected the standard cooldown to be waitable")
	}
	if key != "openai/gpt-4" {
		t.Errorf("candidate key = %q, want openai/gpt-4 (the billing candidate must not win)", key)
	}
	assertCooldownWaitApprox(t, wait, 60*time.Second+cooldownGracePeriod)
}
