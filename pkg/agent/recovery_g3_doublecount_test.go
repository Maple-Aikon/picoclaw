// Package agent — G3 integration tests: ONE truncated response must
// advance truncatedResponseTurnCount by exactly 1, even though the
// response is evaluated twice (main path pipeline_llm.go + handleGoalRecovery
// attempt 0 re-evaluates the SAME exec.response).
//
// These tests drive the REAL pipeline (CallLLM / runTurn), not the
// evaluateRecovery helper directly, so they catch the double-count that
// unit-level tests miss.

package agent

import (
	"context"
	"testing"

	"github.com/sipeed/picoclaw/pkg/providers"
)

// ---------------------------------------------------------------------------
// G3-T1: one truncated response => counter advances by exactly 1.
//
// The provider answers the FIRST call with an empty truncated response and
// the SECOND call with a tool call. The first response walks the truncated
// branch once (main path) and handleGoalRecovery attempt 0 re-evaluates the
// same response — pre-fix that increments the counter a SECOND time.
// Post-fix the counter must be exactly 1.
// ---------------------------------------------------------------------------
func TestTruncatedRecovery_SingleEventAdvancesCounterOnce(t *testing.T) {
	shortenRecoveryBackoffs(t)
	provider := &recoveryTestProvider{
		responses: []*providers.LLMResponse{
			{Content: "", FinishReason: "length"}, // event 1: truncated
			{
				Content: "",
				ToolCalls: []providers.ToolCall{
					{ID: "call-1", Name: "test_tool", Arguments: map[string]any{}},
				},
				FinishReason: "tool_calls",
			}, // retry attempt: productive tool call
		},
	}
	al, agent, cleanup := newTurnCoordTestLoop(t, provider)
	defer cleanup()

	pipeline := NewPipeline(al)
	ws := t.TempDir()
	agent.Workspace = ws
	ts := newTurnState(agent, makeTestProcessOpts("sk_v1_g3"), turnEventScope{
		turnID:  "turn-g3",
		context: newTurnContext(nil, nil, nil),
	})
	ts.channel = "cli"
	ts.chatID = "test-chat"
	ts.iterationCap = 10
	ts.setIteration(1)

	exec, err := pipeline.SetupTurn(context.Background(), ts)
	if err != nil {
		t.Fatalf("SetupTurn: %v", err)
	}
	writeActiveGoalInWorkspace(t, ws, "sk_v1_g3")

	if _, err := pipeline.CallLLM(context.Background(), context.Background(), ts, exec, 1); err != nil {
		t.Fatalf("CallLLM: %v", err)
	}

	if got := ts.truncatedResponseTurnCount; got != 1 {
		t.Errorf("G3: one truncated response must advance the counter by exactly 1, got %d", got)
	}
}

// ---------------------------------------------------------------------------
// G3-T2: the full ladder with an always-truncated provider.
//
// With cap=4 and one increment per event, the ladder must be:
//
//	event 1 -> soft (same iteration)
//	event 2 -> soft (same iteration)
//	event 3 -> hard (bump iteration, goal kept)
//	event 4 -> exhausted (archive goal + turn ends)
//
// Pre-fix the double-count makes this happen in 2 events instead of 4.
// Post-fix the turn must make exactly 4 truncated provider calls.
// ---------------------------------------------------------------------------
func TestTruncatedRecovery_LadderNeedsFourRealEvents(t *testing.T) {
	shortenRecoveryBackoffs(t)
	provider := &truncatedAlwaysProvider{}
	al, ts, pipeline, _, cleanup := truncatedTurnFixture(t, provider, "sk_v1_g3")
	defer cleanup()

	if _, err := al.runTurn(context.Background(), ts, pipeline); err != nil {
		t.Fatalf("runTurn: %v", err)
	}

	// The INVARIANT that holds either way: the counter equals the cap and
	// the turn was declared exhausted.
	if got := ts.truncatedResponseTurnCount; got != TruncatedResponseTurnCap {
		t.Errorf("G3: counter must equal the cap (%d) at exhaustion, got %d", TruncatedResponseTurnCap, got)
	}
	if !ts.truncatedResponseExhausted {
		t.Error("G3: truncatedResponseExhausted must be set at exhaustion")
	}

	// The assertion that DISCRIMINATES pre-fix from post-fix: how many
	// real provider calls the turn had to make.
	//
	// The ladder has exactly 4 steps (cap = 4) and each step consumes ONE
	// truncated response = ONE provider call. A correct turn makes 4
	// calls. Pre-fix the same response was counted twice, so the ladder
	// burned out after 3 calls and the 4th budget slot was never used.
	//
	// Measured (2026-12-17): pre-fix calls=3 / counter=4, post-fix
	// calls=4 / counter=4.
	if got := provider.callCount(); got != TruncatedResponseTurnCap {
		t.Errorf("G3: the ladder needs %d real truncated events (one provider call each), got %d calls — the counter was double-counted",
			TruncatedResponseTurnCap, got)
	}
}

// ---------------------------------------------------------------------------
// G3-T3: the empty-response branch is NOT double-counted either.
//
// Same mechanism: an empty (finish_reason=stop) response is evaluated at
// the main path AND at handleGoalRecovery attempt 0. Pre-fix
// emptyResponseRecoveryCount advances by 2 for one event. Post-fix by 1.
// ---------------------------------------------------------------------------
func TestEmptyResponse_SingleEventAdvancesCounterOnce(t *testing.T) {
	shortenRecoveryBackoffs(t)
	provider := &recoveryTestProvider{
		responses: []*providers.LLMResponse{
			{Content: "", FinishReason: "stop"}, // event 1: empty
			{
				Content: "",
				ToolCalls: []providers.ToolCall{
					{ID: "call-1", Name: "test_tool", Arguments: map[string]any{}},
				},
				FinishReason: "tool_calls",
			}, // retry attempt: productive tool call
		},
	}
	al, agent, cleanup := newTurnCoordTestLoop(t, provider)
	defer cleanup()

	pipeline := NewPipeline(al)
	ws := t.TempDir()
	agent.Workspace = ws
	ts := newTurnState(agent, makeTestProcessOpts("sk_v1_g3e"), turnEventScope{
		turnID:  "turn-g3e",
		context: newTurnContext(nil, nil, nil),
	})
	ts.channel = "cli"
	ts.chatID = "test-chat"
	ts.iterationCap = 10
	ts.setIteration(1)

	exec, err := pipeline.SetupTurn(context.Background(), ts)
	if err != nil {
		t.Fatalf("SetupTurn: %v", err)
	}
	writeActiveGoalInWorkspace(t, ws, "sk_v1_g3e")

	if _, err := pipeline.CallLLM(context.Background(), context.Background(), ts, exec, 1); err != nil {
		t.Fatalf("CallLLM: %v", err)
	}

	if got := ts.emptyResponseRecoveryCount; got != 1 {
		t.Errorf("G3: one empty response must advance the counter by exactly 1, got %d", got)
	}
}
