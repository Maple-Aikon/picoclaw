package agent

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/sipeed/picoclaw/pkg/providers"
)

// c1TrimMockContextManager is a ContextManager stub that returns the SAME
// history on every Assemble call.
//
// It reproduces the failure mode measured on 2026-12-14: the proactive
// compaction (C1) either dies on a 429 (the leaf summary shares the provider
// quota with the turn itself) or never fires at all (everything still lives
// inside the fresh tail), so the post-compaction Assemble hands back an
// unchanged, still-over-budget history. The C1 path must then trim the
// history itself before the LLM call.
//
// Regression guard: the upstream trim call in pkg/agent/pipeline_setup.go
// was dropped in commit 76a0bf10 and stayed missing for weeks, which left
// the turn shipping an over-limit request to the provider.
type c1TrimMockContextManager struct {
	history       []providers.Message
	assembleCalls int
	compactCalls  int
}

func (m *c1TrimMockContextManager) Assemble(
	_ context.Context,
	_ *AssembleRequest,
) (*AssembleResponse, error) {
	m.assembleCalls++
	return &AssembleResponse{
		History: append([]providers.Message(nil), m.history...),
	}, nil
}

func (m *c1TrimMockContextManager) Compact(_ context.Context, _ *CompactRequest) error {
	m.compactCalls++
	return nil
}

func (m *c1TrimMockContextManager) Ingest(_ context.Context, _ *IngestRequest) error {
	return nil
}

func (m *c1TrimMockContextManager) Clear(_ context.Context, _ string) error {
	return nil
}

// c1TrimHistory builds turns of (user, assistant) pairs. Each turn carries a
// unique marker so a test can tell which turns survived the trim.
func c1TrimHistory(turns int, charsPerMsg int) []providers.Message {
	history := make([]providers.Message, 0, turns*2)
	for i := 0; i < turns; i++ {
		marker := fmt.Sprintf("turn%d ", i)
		user := marker + strings.Repeat("u", charsPerMsg)
		assistant := marker + strings.Repeat("a", charsPerMsg)
		history = append(history,
			providers.Message{Role: "user", Content: user},
			providers.Message{Role: "assistant", Content: assistant},
		)
	}
	return history
}

func c1TrimSetup(t *testing.T, cm ContextManager) (*Pipeline, *turnState, *AgentInstance) {
	t.Helper()
	al, agent, cleanup := newTurnCoordTestLoop(t, &mockProvider{})
	t.Cleanup(cleanup)

	opts := makeTestProcessOpts("c1-trim-session")
	ts := newTurnState(agent, opts, turnEventScope{
		turnID:  "turn-c1-trim",
		context: newTurnContext(nil, nil, nil),
	})

	pipeline := NewPipeline(al)
	pipeline.ContextManager = cm
	return pipeline, ts, agent
}

// TestSetupTurnC1TrimsHistoryWhenOverBudget asserts the C1 (proactive
// compaction) path trims the history when the post-compaction rebuild is
// still over budget. Without the upstream trim call the history stays whole
// and the provider receives an over-limit request.
func TestSetupTurnC1TrimsHistoryWhenOverBudget(t *testing.T) {
	cm := &c1TrimMockContextManager{history: c1TrimHistory(4, 4000)}
	pipeline, ts, agent := c1TrimSetup(t, cm)

	agent.MaxTokens = 4096

	// Cost of the prompt WITHOUT any history: the system prompt plus the
	// current turn message. Used to size the window so that only a fraction
	// of the history can fit.
	probeReq := promptBuildRequestForTurn(ts, nil, "", ts.userMessage, nil, pipeline.Cfg)
	probeMsgs := agent.ContextBuilder.BuildMessagesFromPrompt(probeReq)
	probeTokens := 0
	for _, m := range probeMsgs {
		probeTokens += EstimateMessageTokens(m)
	}
	toolDefs := filterToolsByTurnProfile(agent.Tools.ToProviderDefs(), ts.profile)
	toolTokens := EstimateToolDefsTokens(toolDefs)

	oneTurnTokens := 0
	for _, m := range cm.history[:2] {
		oneTurnTokens += EstimateMessageTokens(m)
	}

	// The window fits the system prompt plus ONE turn of history, not four.
	agent.ContextWindow = probeTokens + toolTokens + agent.MaxTokens + oneTurnTokens + 200

	exec, err := pipeline.SetupTurn(context.Background(), ts)
	if err != nil {
		t.Fatalf("SetupTurn: %v", err)
	}

	if cm.compactCalls == 0 {
		t.Fatal("expected the C1 proactive compaction to run")
	}
	if len(exec.history) >= len(cm.history) {
		t.Fatalf("C1 did NOT trim the history: kept %d of %d messages",
			len(exec.history), len(cm.history))
	}
	if len(exec.history) == 0 {
		t.Fatal("expected at least one turn to survive the trim")
	}
	if exec.history[0].Role != "user" {
		t.Fatalf("trimmed history must start at a turn boundary, got role %q", exec.history[0].Role)
	}
	if !reflect.DeepEqual(cm.history[len(cm.history)-len(exec.history):], exec.history) {
		t.Fatal("trimmed history must be a suffix of the assembled history")
	}
	if isOverContextBudget(agent.ContextWindow, exec.messages, toolDefs, agent.MaxTokens) {
		t.Fatalf("post-trim request is still over budget (window %d)", agent.ContextWindow)
	}
}

// TestSetupTurnC1LeavesHistoryAloneWhenWithinBudget asserts the C1 path does
// NOT trim when the request already fits: trimming outside the over-budget
// branch would silently drop context on every turn.
func TestSetupTurnC1LeavesHistoryAloneWhenWithinBudget(t *testing.T) {
	cm := &c1TrimMockContextManager{history: c1TrimHistory(2, 200)}
	pipeline, ts, agent := c1TrimSetup(t, cm)

	agent.MaxTokens = 4096
	agent.ContextWindow = 1000000

	exec, err := pipeline.SetupTurn(context.Background(), ts)
	if err != nil {
		t.Fatalf("SetupTurn: %v", err)
	}
	if cm.compactCalls != 0 {
		t.Fatalf("expected no compaction within budget, got %d calls", cm.compactCalls)
	}
	if len(exec.history) != len(cm.history) {
		t.Fatalf("history must not change within budget: got %d, want %d",
			len(exec.history), len(cm.history))
	}
}
