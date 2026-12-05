package providers

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func makeCandidate(provider, model string) FallbackCandidate {
	return FallbackCandidate{Provider: provider, Model: model}
}

func successRun(content string) func(ctx context.Context, provider, model string) (*LLMResponse, error) {
	return func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		return &LLMResponse{Content: content, FinishReason: "stop"}, nil
	}
}

func TestFallback_SingleCandidate_Success(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{makeCandidate("openai", "gpt-4")}
	result, err := fc.Execute(context.Background(), candidates, successRun("hello"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Response.Content != "hello" {
		t.Errorf("content = %q, want hello", result.Response.Content)
	}
	if result.Provider != "openai" || result.Model != "gpt-4" {
		t.Errorf("provider/model = %s/%s, want openai/gpt-4", result.Provider, result.Model)
	}
}

func TestFallback_SecondCandidateSuccess(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{
		makeCandidate("openai", "gpt-4"),
		makeCandidate("anthropic", "claude-opus"),
	}

	attempt := 0
	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		attempt++
		if attempt == 1 {
			return nil, errors.New("rate limit exceeded")
		}
		return &LLMResponse{Content: "from claude", FinishReason: "stop"}, nil
	}

	result, err := fc.Execute(context.Background(), candidates, run)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Provider != "anthropic" {
		t.Errorf("provider = %q, want anthropic", result.Provider)
	}
	if result.Response.Content != "from claude" {
		t.Errorf("content = %q, want 'from claude'", result.Response.Content)
	}
	if len(result.Attempts) != 1 {
		t.Errorf("attempts = %d, want 1 (failed attempt recorded)", len(result.Attempts))
	}
}

func TestFallback_AllFail(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{
		makeCandidate("openai", "gpt-4"),
		makeCandidate("anthropic", "claude"),
		makeCandidate("groq", "llama"),
	}

	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		return nil, errors.New("rate limit exceeded")
	}

	_, err := fc.Execute(context.Background(), candidates, run)
	if err == nil {
		t.Fatal("expected error when all candidates fail")
	}
	var exhausted *FallbackExhaustedError
	if !errors.As(err, &exhausted) {
		t.Errorf("expected FallbackExhaustedError, got %T: %v", err, err)
	}
	if len(exhausted.Attempts) != 3 {
		t.Errorf("attempts = %d, want 3", len(exhausted.Attempts))
	}
}

func TestFallback_ContextCanceled(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	ctx, cancel := context.WithCancel(context.Background())
	candidates := []FallbackCandidate{
		makeCandidate("openai", "gpt-4"),
		makeCandidate("anthropic", "claude"),
	}

	attempt := 0
	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		attempt++
		if attempt == 1 {
			cancel() // cancel context
			return nil, context.Canceled
		}
		t.Error("should not reach second candidate after cancel")
		return nil, nil
	}

	_, err := fc.Execute(ctx, candidates, run)
	if err != context.Canceled {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

func TestFallback_NonRetriableError(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{
		makeCandidate("openai", "gpt-4"),
		makeCandidate("anthropic", "claude"),
	}

	attempt := 0
	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		attempt++
		return nil, errors.New("string should match pattern")
	}

	_, err := fc.Execute(context.Background(), candidates, run)
	if err == nil {
		t.Fatal("expected error for non-retriable")
	}
	var fe *FailoverError
	if !errors.As(err, &fe) {
		t.Fatalf("expected FailoverError, got %T", err)
	}
	if fe.Reason != FailoverFormat {
		t.Errorf("reason = %q, want format", fe.Reason)
	}
	if attempt != 1 {
		t.Errorf("attempt = %d, want 1 (non-retriable should not try next)", attempt)
	}
}

func TestFallback_CooldownSkip(t *testing.T) {
	now := time.Now()
	ct, _ := newTestTracker(now)
	fc := NewFallbackChain(ct, nil)

	// Put openai/gpt-4 in cooldown (using ModelKey now)
	ct.MarkFailure(ModelKey("openai", "gpt-4"), FailoverRateLimit)

	candidates := []FallbackCandidate{
		makeCandidate("openai", "gpt-4"),
		makeCandidate("anthropic", "claude"),
	}

	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		if provider == "openai" {
			t.Error("should not call openai (in cooldown)")
		}
		return &LLMResponse{Content: "claude response", FinishReason: "stop"}, nil
	}

	result, err := fc.Execute(context.Background(), candidates, run)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Provider != "anthropic" {
		t.Errorf("provider = %q, want anthropic", result.Provider)
	}
	// Should have 1 skipped attempt
	skipped := 0
	for _, a := range result.Attempts {
		if a.Skipped {
			skipped++
		}
	}
	if skipped != 1 {
		t.Errorf("skipped = %d, want 1", skipped)
	}
}

func TestFallback_AllInCooldown(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	// Put all models in cooldown (using ModelKey now)
	ct.MarkFailure(ModelKey("openai", "gpt-4"), FailoverRateLimit)
	ct.MarkFailure(ModelKey("anthropic", "claude"), FailoverBilling)

	candidates := []FallbackCandidate{
		makeCandidate("openai", "gpt-4"),
		makeCandidate("anthropic", "claude"),
	}

	_, err := fc.Execute(context.Background(), candidates,
		func(ctx context.Context, provider, model string) (*LLMResponse, error) {
			t.Error("should not call any provider (all in cooldown)")
			return nil, nil
		})

	if err == nil {
		t.Fatal("expected error when all in cooldown")
	}
	var exhausted *FallbackExhaustedError
	if !errors.As(err, &exhausted) {
		t.Fatalf("expected FallbackExhaustedError, got %T", err)
	}
}

func TestFallback_NoCandidates(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	_, err := fc.Execute(context.Background(), nil, successRun("ok"))
	if err == nil {
		t.Error("expected error for empty candidates")
	}
}

func TestFallback_EmptyFallbacks(t *testing.T) {
	// Single primary, no fallbacks: should work like direct call
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{makeCandidate("openai", "gpt-4")}
	result, err := fc.Execute(context.Background(), candidates, successRun("ok"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Response.Content != "ok" {
		t.Error("expected success with single candidate")
	}
}

func TestFallback_UnclassifiedError(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{
		makeCandidate("openai", "gpt-4"),
		makeCandidate("anthropic", "claude"),
	}

	attempt := 0
	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		attempt++
		return nil, errors.New("completely unknown internal error")
	}

	_, err := fc.Execute(context.Background(), candidates, run)
	if err == nil {
		t.Fatal("expected error for unclassified error")
	}
	if attempt != 1 {
		t.Errorf("attempt = %d, want 1 (should not fallback on unclassified)", attempt)
	}
}

func assertFallbackErrorFallsBack(
	t *testing.T,
	primaryProvider string,
	primaryModel string,
	initialErr error,
	successContent string,
	expectedReason FailoverReason,
) {
	t.Helper()

	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{
		makeCandidate(primaryProvider, primaryModel),
		makeCandidate("anthropic", "claude"),
	}

	attempt := 0
	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		attempt++
		if attempt == 1 {
			return nil, initialErr
		}
		return &LLMResponse{Content: successContent, FinishReason: "stop"}, nil
	}

	result, err := fc.Execute(context.Background(), candidates, run)
	if err != nil {
		t.Fatalf("expected fallback success, got error: %v", err)
	}
	if attempt != 2 {
		t.Fatalf("attempt = %d, want 2", attempt)
	}
	if result.Provider != "anthropic" || result.Model != "claude" {
		t.Fatalf("result = %s/%s, want anthropic/claude", result.Provider, result.Model)
	}
	if len(result.Attempts) != 1 {
		t.Fatalf("attempts = %d, want 1 failed attempt recorded", len(result.Attempts))
	}
	if result.Attempts[0].Reason != expectedReason {
		t.Fatalf("attempt reason = %q, want %s", result.Attempts[0].Reason, expectedReason)
	}
}

func TestFallback_NetworkErrorFallsBack(t *testing.T) {
	assertFallbackErrorFallsBack(
		t,
		"minimax",
		"minimax-m2.7",
		errors.New(
			`failed to send request: Post "https://opencode.ai/zen/go/v1/chat/completions": tls: bad record MAC`,
		),
		"fallback ok",
		FailoverNetwork,
	)
}

func TestFallback_TimeoutErrorFallsBack(t *testing.T) {
	assertFallbackErrorFallsBack(
		t,
		"openai",
		"gpt-4",
		errors.New("failed to send request: Post \"https://example.com\": i/o timeout"),
		"timeout fallback ok",
		FailoverTimeout,
	)
}

func TestFallback_SuccessResetsCooldown(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{makeCandidate("openai", "gpt-4")}
	modelKey := ModelKey("openai", "gpt-4")

	attempt := 0
	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		attempt++
		if attempt == 1 {
			ct.MarkFailure(modelKey, FailoverRateLimit) // simulate failure tracked elsewhere
		}
		return &LLMResponse{Content: "ok", FinishReason: "stop"}, nil
	}

	_, err := fc.Execute(context.Background(), candidates, run)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ct.IsAvailable(modelKey) {
		t.Error("success should reset cooldown")
	}
}

func assertLocalRateLimitSkipsToHealthyFallback(
	t *testing.T,
	primaryKey string,
	fallbackKey string,
	fallbackProvider string,
	fallbackModel string,
	execute func(context.Context, *FallbackChain, []FallbackCandidate,
		func(context.Context, string, string) (*LLMResponse, error),
	) (*FallbackResult, error),
	responseContent string,
) {
	t.Helper()

	ct := NewCooldownTracker()
	rl := NewRateLimiterRegistry()
	rl.Register(primaryKey, 1)
	if err := rl.Wait(context.Background(), primaryKey); err != nil {
		t.Fatalf("failed to pre-drain primary limiter: %v", err)
	}

	fc := NewFallbackChain(ct, rl)
	candidates := []FallbackCandidate{
		{Provider: "openai", Model: "gpt-4o", IdentityKey: primaryKey},
		{Provider: fallbackProvider, Model: fallbackModel, IdentityKey: fallbackKey},
	}

	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		if provider != fallbackProvider || model != fallbackModel {
			t.Fatalf("expected fallback candidate to run, got %s/%s", provider, model)
		}
		return &LLMResponse{Content: responseContent, FinishReason: "stop"}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	result, err := execute(ctx, fc, candidates, run)
	if err != nil {
		t.Fatalf("expected fallback success, got error: %v", err)
	}
	if result.Provider != fallbackProvider || result.Model != fallbackModel {
		t.Fatalf("result = %s/%s, want %s/%s", result.Provider, result.Model, fallbackProvider, fallbackModel)
	}
	if len(result.Attempts) != 1 || !result.Attempts[0].Skipped {
		t.Fatalf("expected one skipped primary attempt, got %+v", result.Attempts)
	}
}

func TestFallback_LocalRateLimitSkipsToHealthyFallback(t *testing.T) {
	assertLocalRateLimitSkipsToHealthyFallback(
		t,
		"model_name:primary",
		"model_name:fallback",
		"anthropic",
		"claude",
		func(
			ctx context.Context,
			fc *FallbackChain,
			candidates []FallbackCandidate,
			run func(context.Context, string, string) (*LLMResponse, error),
		) (*FallbackResult, error) {
			return fc.Execute(ctx, candidates, run)
		},
		"fallback ok",
	)
}

// --- Image Fallback Tests ---

func TestImageFallback_Success(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{makeCandidate("openai", "gpt-4o")}
	result, err := fc.ExecuteImage(context.Background(), candidates, successRun("image result"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Response.Content != "image result" {
		t.Error("expected image result")
	}
}

func TestImageFallback_DimensionError(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{
		makeCandidate("openai", "gpt-4o"),
		makeCandidate("anthropic", "claude"),
	}

	attempt := 0
	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		attempt++
		return nil, errors.New("image dimensions exceed max 4096x4096")
	}

	_, err := fc.ExecuteImage(context.Background(), candidates, run)
	if err == nil {
		t.Fatal("expected error for image dimension error")
	}
	if attempt != 1 {
		t.Errorf("attempt = %d, want 1 (image dimension error should not retry)", attempt)
	}
}

func TestImageFallback_SizeError(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{
		makeCandidate("openai", "gpt-4o"),
		makeCandidate("anthropic", "claude"),
	}

	attempt := 0
	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		attempt++
		return nil, errors.New("image exceeds 20 mb")
	}

	_, err := fc.ExecuteImage(context.Background(), candidates, run)
	if err == nil {
		t.Fatal("expected error for image size error")
	}
	if attempt != 1 {
		t.Errorf("attempt = %d, want 1 (image size error should not retry)", attempt)
	}
}

func TestImageFallback_RetryOnOtherErrors(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	candidates := []FallbackCandidate{
		makeCandidate("openai", "gpt-4o"),
		makeCandidate("anthropic", "claude-sonnet"),
	}

	attempt := 0
	run := func(ctx context.Context, provider, model string) (*LLMResponse, error) {
		attempt++
		if attempt == 1 {
			return nil, errors.New("rate limit exceeded")
		}
		return &LLMResponse{Content: "image ok", FinishReason: "stop"}, nil
	}

	result, err := fc.ExecuteImage(context.Background(), candidates, run)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Provider != "anthropic" {
		t.Errorf("provider = %q, want anthropic", result.Provider)
	}
}

func TestImageFallback_LocalRateLimitSkipsToHealthyFallback(t *testing.T) {
	assertLocalRateLimitSkipsToHealthyFallback(
		t,
		"model_name:primary-image",
		"model_name:fallback-image",
		"anthropic",
		"claude-sonnet",
		func(
			ctx context.Context,
			fc *FallbackChain,
			candidates []FallbackCandidate,
			run func(context.Context, string, string) (*LLMResponse, error),
		) (*FallbackResult, error) {
			return fc.ExecuteImage(ctx, candidates, run)
		},
		"image fallback ok",
	)
}

func TestImageFallback_NoCandidates(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)

	_, err := fc.ExecuteImage(context.Background(), nil, successRun("ok"))
	if err == nil {
		t.Error("expected error for empty candidates")
	}
}

// --- ResolveCandidates Tests ---

func TestResolveCandidates_Simple(t *testing.T) {
	cfg := ModelConfig{
		Primary:   "gpt-4",
		Fallbacks: []string{"anthropic/claude-opus", "groq/llama-3"},
	}

	candidates := ResolveCandidates(cfg, "openai")
	if len(candidates) != 3 {
		t.Fatalf("candidates = %d, want 3", len(candidates))
	}

	if candidates[0].Provider != "openai" || candidates[0].Model != "gpt-4" {
		t.Errorf("candidate[0] = %s/%s, want openai/gpt-4", candidates[0].Provider, candidates[0].Model)
	}
	if candidates[1].Provider != "anthropic" || candidates[1].Model != "claude-opus" {
		t.Errorf("candidate[1] = %s/%s, want anthropic/claude-opus", candidates[1].Provider, candidates[1].Model)
	}
	if candidates[2].Provider != "groq" || candidates[2].Model != "llama-3" {
		t.Errorf("candidate[2] = %s/%s, want groq/llama-3", candidates[2].Provider, candidates[2].Model)
	}
}

func TestResolveCandidates_Deduplication(t *testing.T) {
	cfg := ModelConfig{
		Primary:   "openai/gpt-4",
		Fallbacks: []string{"openai/gpt-4", "anthropic/claude"},
	}

	candidates := ResolveCandidates(cfg, "default")
	if len(candidates) != 2 {
		t.Errorf("candidates = %d, want 2 (duplicate removed)", len(candidates))
	}
}

func TestResolveCandidates_EmptyFallbacks(t *testing.T) {
	cfg := ModelConfig{
		Primary:   "gpt-4",
		Fallbacks: nil,
	}

	candidates := ResolveCandidates(cfg, "openai")
	if len(candidates) != 1 {
		t.Errorf("candidates = %d, want 1", len(candidates))
	}
}

func TestResolveCandidates_EmptyPrimary(t *testing.T) {
	cfg := ModelConfig{
		Primary:   "",
		Fallbacks: []string{"anthropic/claude"},
	}

	candidates := ResolveCandidates(cfg, "openai")
	if len(candidates) != 1 {
		t.Errorf("candidates = %d, want 1", len(candidates))
	}
}

func TestResolveCandidatesWithLookup_AliasResolvesToNestedModel(t *testing.T) {
	cfg := ModelConfig{
		Primary:   "step-3.5-flash",
		Fallbacks: nil,
	}

	lookup := func(raw string) (string, bool) {
		if raw == "step-3.5-flash" {
			return "openrouter/stepfun/step-3.5-flash:free", true
		}
		return "", false
	}

	candidates := ResolveCandidatesWithLookup(cfg, "", lookup)
	if len(candidates) != 1 {
		t.Fatalf("candidates = %d, want 1", len(candidates))
	}
	if candidates[0].Provider != "openrouter" {
		t.Fatalf("provider = %q, want openrouter", candidates[0].Provider)
	}
	if candidates[0].Model != "stepfun/step-3.5-flash:free" {
		t.Fatalf("model = %q, want stepfun/step-3.5-flash:free", candidates[0].Model)
	}
}

func TestResolveCandidatesWithLookup_DeduplicateAfterLookup(t *testing.T) {
	cfg := ModelConfig{
		Primary:   "step-3.5-flash",
		Fallbacks: []string{"openrouter/stepfun/step-3.5-flash:free"},
	}

	lookup := func(raw string) (string, bool) {
		if raw == "step-3.5-flash" {
			return "openrouter/stepfun/step-3.5-flash:free", true
		}
		return "", false
	}

	candidates := ResolveCandidatesWithLookup(cfg, "", lookup)
	if len(candidates) != 1 {
		t.Fatalf("candidates = %d, want 1", len(candidates))
	}
}

func TestResolveCandidatesWithLookup_AliasWithoutProtocolUsesDefaultProvider(t *testing.T) {
	cfg := ModelConfig{
		Primary:   "glm-5",
		Fallbacks: nil,
	}

	lookup := func(raw string) (string, bool) {
		if raw == "glm-5" {
			return "glm-5", true
		}
		return "", false
	}

	candidates := ResolveCandidatesWithLookup(cfg, "openai", lookup)
	if len(candidates) != 1 {
		t.Fatalf("candidates = %d, want 1", len(candidates))
	}
	if candidates[0].Provider != "openai" {
		t.Fatalf("provider = %q, want openai", candidates[0].Provider)
	}
	if candidates[0].Model != "glm-5" {
		t.Fatalf("model = %q, want glm-5", candidates[0].Model)
	}
}

func TestFallbackExhaustedError_Message(t *testing.T) {
	e := &FallbackExhaustedError{
		Attempts: []FallbackAttempt{
			{
				Provider: "openai",
				Model:    "gpt-4",
				Error:    errors.New("rate limited"),
				Reason:   FailoverRateLimit,
				Duration: 500 * time.Millisecond,
			},
			{Provider: "anthropic", Model: "claude", Skipped: true},
		},
	}
	msg := e.Error()
	if msg == "" {
		t.Error("expected non-empty error message")
	}
}

// TestFallback_AllSkipped_ReturnsPerCandidateCooldownState verifies that the
// all-skipped path returns the TYPED cooldown error and that every attempt
// carries its own cooldown state, identity key and remaining time.
func TestFallback_AllSkipped_ReturnsPerCandidateCooldownState(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)
	// Candidate A: standard cooldown (waitable). Candidate B: billing disable (never waitable).
	ct.MarkFailure(ModelKey("openai", "gpt-4"), FailoverRateLimit)
	ct.MarkFailure(ModelKey("anthropic", "claude"), FailoverBilling)

	candidates := []FallbackCandidate{
		makeCandidate("openai", "gpt-4"),
		makeCandidate("anthropic", "claude"),
	}
	_, err := fc.Execute(context.Background(), candidates,
		func(ctx context.Context, provider, model string) (*LLMResponse, error) {
			t.Error("should not call any provider (all in cooldown)")
			return nil, nil
		})

	var cooldownErr *CooldownExhaustedError
	if !errors.As(err, &cooldownErr) {
		t.Fatalf("expected *CooldownExhaustedError, got %T: %v", err, err)
	}

	waitable := cooldownErr.WaitableCandidates()
	if len(waitable) != 1 {
		t.Fatalf("waitable candidates = %d, want 1", len(waitable))
	}
	if waitable[0].IdentityKey == "" {
		t.Error("attempt must carry IdentityKey")
	}
	if waitable[0].CooldownState != CooldownStateStandard {
		t.Errorf("state = %q, want %q", waitable[0].CooldownState, CooldownStateStandard)
	}
	if waitable[0].CooldownRemaining <= 0 {
		t.Errorf("remaining = %v, want > 0", waitable[0].CooldownRemaining)
	}

	billing := cooldownErr.BillingBlockedCandidates()
	if len(billing) != 1 {
		t.Fatalf("billing candidates = %d, want 1", len(billing))
	}
	if billing[0].CooldownState != CooldownStateBilling {
		t.Errorf("state = %q, want %q", billing[0].CooldownState, CooldownStateBilling)
	}

	// The typed error must still unwrap to *FallbackExhaustedError.
	var exhausted *FallbackExhaustedError
	if !errors.As(err, &exhausted) {
		t.Error("must still unwrap to *FallbackExhaustedError for existing callers")
	}
}

// TestFallback_AllSkipped_KeepsExistingErrorWording pins the delegated
// message: the existing wording must survive so log greps stay valid.
func TestFallback_AllSkipped_KeepsExistingErrorWording(t *testing.T) {
	ct := NewCooldownTracker()
	fc := NewFallbackChain(ct, nil)
	ct.MarkFailure(ModelKey("openai", "gpt-4"), FailoverRateLimit)
	ct.MarkFailure(ModelKey("anthropic", "claude"), FailoverBilling)

	_, err := fc.Execute(context.Background(),
		[]FallbackCandidate{
			makeCandidate("openai", "gpt-4"),
			makeCandidate("anthropic", "claude"),
		},
		func(ctx context.Context, provider, model string) (*LLMResponse, error) {
			return nil, nil
		})
	if err == nil {
		t.Fatal("expected error when all in cooldown")
	}
	if !strings.Contains(err.Error(), "skipped (cooldown)") {
		t.Errorf("Error() must preserve the existing wording, got %q", err.Error())
	}
}

// TestCooldownExhaustedError_ErrorNeverPanics: a zero-value
// CooldownExhaustedError must not panic when its message is rendered - the
// error is constructed from another package too.
func TestCooldownExhaustedError_ErrorNeverPanics(t *testing.T) {
	e := NewCooldownExhaustedError(nil)
	if e.Error() == "" {
		t.Error("Error() must return a non-empty message")
	}
	if e.Unwrap() == nil {
		t.Error("Unwrap() must return a non-nil inner error")
	}

	// A nil receiver must be safe too: the helpers are called on a value
	// that may be absent.
	var nilErr *CooldownExhaustedError
	if got := nilErr.WaitableCandidates(); got != nil {
		t.Errorf("WaitableCandidates() on nil = %v, want nil", got)
	}
	if got := nilErr.BillingBlockedCandidates(); got != nil {
		t.Errorf("BillingBlockedCandidates() on nil = %v, want nil", got)
	}
	if _, ok := nilErr.ShortestWaitable(); ok {
		t.Error("ShortestWaitable() on nil must report no waitable candidate")
	}
}

// TestCooldownWaitDuration_ShortestWaitable pins the pkg/providers helper.
func TestCooldownWaitDuration_ShortestWaitable(t *testing.T) {
	ce := NewCooldownExhaustedError([]FallbackAttempt{
		{Provider: "openai", Model: "gpt-4", IdentityKey: "openai/gpt-4", Skipped: true,
			CooldownState: CooldownStateStandard, CooldownRemaining: 5 * time.Minute},
		{Provider: "anthropic", Model: "claude", IdentityKey: "anthropic/claude", Skipped: true,
			CooldownState: CooldownStateStandard, CooldownRemaining: time.Minute},
		{Provider: "billing", Model: "x", IdentityKey: "billing/x", Skipped: true,
			CooldownState: CooldownStateBilling, CooldownRemaining: 5 * time.Hour},
	})
	if got := CooldownWaitDuration(ce); got != time.Minute {
		t.Errorf("CooldownWaitDuration = %v, want 1m", got)
	}
	if got := CooldownWaitDuration(errors.New("boom")); got != 0 {
		t.Errorf("CooldownWaitDuration(non-cooldown) = %v, want 0", got)
	}
}

// TestFallback_ShortestWaitableCandidateIsActuallyAttemptedFirst is the
// END-TO-END proof of D1: after the wait, the candidate with the SHORTEST
// waitable cooldown is really the first one the chain calls.
//
// The configuration order is deliberately AGAINST the expected outcome: the
// long-cooldown candidate is configured FIRST and the short-cooldown one
// second. If the chain simply walked the configuration order, the long
// candidate would be attempted first (or, while it is still in cooldown,
// the short one would still be skipped).
//
// The mechanism that makes D1 work without any reordering API is the
// per-candidate cooldown skip: while the long candidate is still in
// cooldown it is skipped, so the short candidate - whose cooldown has just
// expired - is the first one actually invoked.
//
// The clock is a fake (nowFunc), so the cooldown expiry is deterministic and
// nothing is slept.
func TestFallback_ShortestWaitableCandidateIsActuallyAttemptedFirst(t *testing.T) {
	now := time.Now()
	ct, current := newTestTracker(now)
	chain := NewFallbackChain(ct, nil)

	// Config order: LONG first, SHORT second.
	const longKey = "anthropic/claude-opus"
	const shortKey = "openai/gpt-4"
	candidates := []FallbackCandidate{
		{Provider: "anthropic", Model: "claude-opus", IdentityKey: longKey},
		{Provider: "openai", Model: "gpt-4", IdentityKey: shortKey},
	}

	// One failure => 60s standard cooldown (1st tier).
	ct.MarkFailure(longKey, FailoverRateLimit)
	// Two failures => 300s standard cooldown (2nd tier).
	ct.MarkFailure(longKey, FailoverRateLimit)
	// One failure => 60s standard cooldown (1st tier): the SHORTEST.
	ct.MarkFailure(shortKey, FailoverRateLimit)

	// Attempt 1: both candidates are in cooldown => typed cooldown error.
	_, err := chain.ExecuteCandidate(
		context.Background(),
		candidates,
		func(ctx context.Context, c FallbackCandidate) (*LLMResponse, error) {
			return nil, errors.New("must not be called while every candidate is in cooldown")
		},
	)
	var ce *CooldownExhaustedError
	if !errors.As(err, &ce) {
		t.Fatalf("expected a typed cooldown error, got %T: %v", err, err)
	}
	shortest, ok := ce.ShortestWaitable()
	if !ok {
		t.Fatal("expected a waitable candidate")
	}
	if shortest.IdentityKey != shortKey {
		t.Fatalf("shortest waitable = %q, want %q", shortest.IdentityKey, shortKey)
	}

	// The wait ends: the short cooldown (60s) has expired, the long one
	// (300s) has not. This is exactly the state the cooldown-aware wait
	// produces when it sleeps for the shortest waitable candidate.
	*current = now.Add(61 * time.Second)

	// Attempt 2: the chain must now CALL the short candidate.
	var called []string
	result, err := chain.ExecuteCandidate(
		context.Background(),
		candidates,
		func(ctx context.Context, c FallbackCandidate) (*LLMResponse, error) {
			called = append(called, c.IdentityKey)
			return &LLMResponse{Content: "ok"}, nil
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(called) != 1 {
		t.Fatalf("called = %v, want exactly one candidate", called)
	}
	if called[0] != shortKey {
		t.Errorf("first candidate called = %q, want %q (the shortest waitable one)",
			called[0], shortKey)
	}
	if result.IdentityKey != shortKey {
		t.Errorf("result identity = %q, want %q", result.IdentityKey, shortKey)
	}
}

// TestFallback_StillCooldownCandidateIsSkippedWhileAnotherExpires is the
// companion control: it proves the previous test is not passing by accident.
//
// Here the candidate that expires FIRST is configured SECOND, so the first
// configured candidate is still in cooldown when the chain runs. It must be
// SKIPPED (not called), and the expired one must be the one called.
func TestFallback_StillCooldownCandidateIsSkippedWhileAnotherExpires(t *testing.T) {
	now := time.Now()
	ct, current := newTestTracker(now)
	chain := NewFallbackChain(ct, nil)

	const shortKey = "openai/gpt-4"
	const longKey = "anthropic/claude-opus"
	candidates := []FallbackCandidate{
		{Provider: "anthropic", Model: "claude-opus", IdentityKey: longKey},
		{Provider: "openai", Model: "gpt-4", IdentityKey: shortKey},
	}

	ct.MarkFailure(longKey, FailoverRateLimit)
	ct.MarkFailure(longKey, FailoverRateLimit)
	ct.MarkFailure(shortKey, FailoverRateLimit)

	*current = now.Add(61 * time.Second)

	var called []string
	result, err := chain.ExecuteCandidate(
		context.Background(),
		candidates,
		func(ctx context.Context, c FallbackCandidate) (*LLMResponse, error) {
			called = append(called, c.IdentityKey)
			return &LLMResponse{Content: "ok"}, nil
		},
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(called) != 1 || called[0] != shortKey {
		t.Errorf("called = %v, want exactly [%s]", called, shortKey)
	}
	// The still-cooling candidate must be recorded as SKIPPED, so the
	// caller can see why it was not attempted.
	var sawSkipped bool
	for _, a := range result.Attempts {
		if a.IdentityKey == longKey && a.Skipped {
			sawSkipped = true
		}
	}
	if !sawSkipped {
		t.Errorf("the still-cooling candidate %q must be recorded as skipped", longKey)
	}
}
