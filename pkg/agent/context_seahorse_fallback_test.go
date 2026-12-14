package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/sipeed/picoclaw/pkg/providers"
	"github.com/sipeed/picoclaw/pkg/seahorse"
)

// --- seahorseCompleteFn: fallback chain (2026-12-14) ---
//
// The summarizer used to call the primary provider directly, so a single
// 429 ("Token Plan usage limit reached") killed the leaf summary and, with
// it, the whole compaction call. These tests pin the new behaviour: the
// summarizer goes through the same fallback chain the chat path uses.
//
// The chain matters because the candidates sit on different quota pools:
// the primary talks to api.minimax.io directly, while the LiteLLM fallback
// holds its own MiniMax credential. The chat path already recovered from
// this exact 429 through the same chain (21 successful failovers recorded
// in gateway.log on 2026-12-14).

// newFallbackTestAgentLoop builds an AgentLoop with just a fallback chain
// and no registry, plus an agent instance whose candidates point at the
// given providers.
//
// With no registry, seahorseCompleteFn keeps the agent it was handed, so
// the test exercises the candidate resolution directly.
func newFallbackTestAgentLoop(
	t *testing.T,
	agent *AgentInstance,
) *AgentLoop {
	t.Helper()
	al := &AgentLoop{}
	al.fallback = providers.NewFallbackChain(
		providers.NewCooldownTracker(),
		providers.NewRateLimiterRegistry(),
	)
	return al
}

func TestSeahorseCompleteFnFailsOverAfterRateLimit(t *testing.T) {
	var calls []string

	failing := &seahorseTestProvider{
		chatFn: func(
			ctx context.Context,
			messages []providers.Message,
			tools []providers.ToolDefinition,
			model string,
			options map[string]any,
		) (*providers.LLMResponse, error) {
			calls = append(calls, "primary:"+model)
			return nil, errors.New("rate limited (429): Token Plan usage limit reached")
		},
	}
	succeeding := &seahorseTestProvider{
		chatFn: func(
			ctx context.Context,
			messages []providers.Message,
			tools []providers.ToolDefinition,
			model string,
			options map[string]any,
		) (*providers.LLMResponse, error) {
			calls = append(calls, "fallback:"+model)
			return &providers.LLMResponse{Content: "summary from the fallback pool"}, nil
		},
	}

	agent := &AgentInstance{
		ID:       "main",
		Model:    "primary-alias",
		Provider: failing,
		Candidates: []providers.FallbackCandidate{
			{Provider: "prov-a", Model: "model-a", IdentityKey: "model_name:primary"},
			{Provider: "prov-b", Model: "model-b", IdentityKey: "model_name:fallback"},
		},
		CandidateProviders: map[string]providers.LLMProvider{
			providers.ModelKey("prov-a", "model-a"): failing,
			providers.ModelKey("prov-b", "model-b"): succeeding,
		},
	}

	al := newFallbackTestAgentLoop(t, agent)
	completeFn := al.seahorseCompleteFn(agent)

	content, err := completeFn(context.Background(), "summarize this", seahorse.CompleteOptions{
		MaxTokens:   500,
		Temperature: 0.3,
	})
	if err != nil {
		t.Fatalf("seahorseCompleteFn must fail over after a rate limit: %v", err)
	}
	if content != "summary from the fallback pool" {
		t.Errorf("content = %q, want the fallback provider's summary", content)
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %v, want 2 (primary then fallback)", calls)
	}
	if calls[0] != "primary:model-a" {
		t.Errorf("first call = %q, want primary:model-a", calls[0])
	}
	if calls[1] != "fallback:model-b" {
		t.Errorf("second call = %q, want fallback:model-b", calls[1])
	}
}

func TestSeahorseCompleteFnReturnsTypedErrorWhenEveryCandidateFails(t *testing.T) {
	failing := &seahorseTestProvider{
		chatFn: func(
			ctx context.Context,
			messages []providers.Message,
			tools []providers.ToolDefinition,
			model string,
			options map[string]any,
		) (*providers.LLMResponse, error) {
			return nil, errors.New("rate limited (429): Token Plan usage limit reached")
		},
	}

	agent := &AgentInstance{
		ID:       "main",
		Model:    "primary-alias",
		Provider: failing,
		Candidates: []providers.FallbackCandidate{
			{Provider: "prov-a", Model: "model-a", IdentityKey: "model_name:primary"},
			{Provider: "prov-b", Model: "model-b", IdentityKey: "model_name:fallback"},
		},
		CandidateProviders: map[string]providers.LLMProvider{
			providers.ModelKey("prov-a", "model-a"): failing,
			providers.ModelKey("prov-b", "model-b"): failing,
		},
	}

	al := newFallbackTestAgentLoop(t, agent)
	completeFn := al.seahorseCompleteFn(agent)

	_, err := completeFn(context.Background(), "summarize this", seahorse.CompleteOptions{})
	if err == nil {
		t.Fatal("expected an error when every candidate fails")
	}
	// The typed error is what lets seahorse recognise the failure as a
	// quota failure (providers.ClassifyError understands it) and fall back
	// to the deterministic truncation instead of dying.
	var exhausted *providers.FallbackExhaustedError
	if !errors.As(err, &exhausted) {
		t.Errorf("error = %T (%v), want *providers.FallbackExhaustedError", err, err)
	}
}

func TestSeahorseCompleteFnUsesPrimaryDirectlyWithSingleCandidate(t *testing.T) {
	var calls []string

	only := &seahorseTestProvider{
		chatFn: func(
			ctx context.Context,
			messages []providers.Message,
			tools []providers.ToolDefinition,
			model string,
			options map[string]any,
		) (*providers.LLMResponse, error) {
			calls = append(calls, model)
			return &providers.LLMResponse{Content: "single-candidate summary"}, nil
		},
	}

	agent := &AgentInstance{
		ID:       "main",
		Model:    "primary-alias",
		Provider: only,
		Candidates: []providers.FallbackCandidate{
			{Provider: "prov-a", Model: "model-a", IdentityKey: "model_name:primary"},
		},
		CandidateProviders: map[string]providers.LLMProvider{
			providers.ModelKey("prov-a", "model-a"): only,
		},
	}

	al := newFallbackTestAgentLoop(t, agent)
	completeFn := al.seahorseCompleteFn(agent)

	content, err := completeFn(context.Background(), "summarize this", seahorse.CompleteOptions{})
	if err != nil {
		t.Fatalf("seahorseCompleteFn: %v", err)
	}
	if content != "single-candidate summary" {
		t.Errorf("content = %q, want the single-candidate summary", content)
	}
	// With nothing to fail over to, the previous direct-call behaviour is
	// kept: the primary provider is called with the agent's model.
	if len(calls) != 1 {
		t.Fatalf("calls = %v, want 1", calls)
	}
	if calls[0] != "primary-alias" {
		t.Errorf("model = %q, want primary-alias", calls[0])
	}
}

func TestSeahorseCompleteFnWithoutChainUsesPrimaryDirectly(t *testing.T) {
	var calls []string

	only := &seahorseTestProvider{
		chatFn: func(
			ctx context.Context,
			messages []providers.Message,
			tools []providers.ToolDefinition,
			model string,
			options map[string]any,
		) (*providers.LLMResponse, error) {
			calls = append(calls, model)
			return &providers.LLMResponse{Content: "no-chain summary"}, nil
		},
	}

	agent := &AgentInstance{
		ID:       "main",
		Model:    "primary-alias",
		Provider: only,
		Candidates: []providers.FallbackCandidate{
			{Provider: "prov-a", Model: "model-a", IdentityKey: "model_name:primary"},
			{Provider: "prov-b", Model: "model-b", IdentityKey: "model_name:fallback"},
		},
		CandidateProviders: map[string]providers.LLMProvider{
			providers.ModelKey("prov-a", "model-a"): only,
			providers.ModelKey("prov-b", "model-b"): only,
		},
	}

	// No fallback chain at all.
	al := &AgentLoop{}
	completeFn := al.seahorseCompleteFn(agent)

	content, err := completeFn(context.Background(), "summarize this", seahorse.CompleteOptions{})
	if err != nil {
		t.Fatalf("seahorseCompleteFn: %v", err)
	}
	if content != "no-chain summary" {
		t.Errorf("content = %q, want the no-chain summary", content)
	}
	if len(calls) != 1 {
		t.Fatalf("calls = %v, want 1 (no chain means a direct call)", calls)
	}
	if calls[0] != "primary-alias" {
		t.Errorf("model = %q, want primary-alias", calls[0])
	}
}
