// PicoClaw - Ultra-lightweight personal AI agent
// Inspired by and based on nanobot: https://github.com/HKUDS/nanobot
// License: MIT
//
// # Copyright (c) 2026 PicoClaw contributors
//
// F5 (RC2) - truncated-response recovery.
//
// Root cause of RC2: the provider CUT the response off (finish_reason =
// length / truncated / max_tokens) because thinking consumed the whole
// output-token budget. Content == "" but the model never got to speak.
//
// Before this fix the empty-content response was handled by the generic
// "the model returned an empty response" branch, which:
//   - told the user a lie about the cause,
//   - and, after its 3-shot cap, archived the goal with the generic
//     "bexhausted:goal_recovery" reason.
//
// These tests cover the F5 branch: soft -> soft -> hard (bump iteration,
// goal KEPT) -> exhausted (archive goal + turn ends), the truthful
// user-facing message, and the nil-safety of the finish-reason accessor.
package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/agent/goal"
	"github.com/sipeed/picoclaw/pkg/providers"
)

// truncatedAlwaysProvider answers EVERY call with an empty response whose
// finish_reason says the provider cut it off - the RC2 signature.
type truncatedAlwaysProvider struct {
	mu       sync.Mutex
	calls    int
	captured [][]providers.Message
}

func (p *truncatedAlwaysProvider) Chat(
	ctx context.Context,
	messages []providers.Message,
	toolDefs []providers.ToolDefinition,
	model string,
	opts map[string]any,
) (*providers.LLMResponse, error) {
	if isTaskExtractionCall(messages, toolDefs, opts) {
		return &providers.LLMResponse{Content: taskExtractionResponse(messages)}, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.captured = append(p.captured, append([]providers.Message{}, messages...))
	p.calls++
	return &providers.LLMResponse{Content: "", FinishReason: "length"}, nil
}

func (p *truncatedAlwaysProvider) GetDefaultModel() string { return "truncated-model" }

func (p *truncatedAlwaysProvider) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

func (p *truncatedAlwaysProvider) wires() [][]providers.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([][]providers.Message, len(p.captured))
	copy(out, p.captured)
	return out
}

// wireContent joins the content of every message in one captured wire.
func wireContent(msgs []providers.Message) string {
	parts := make([]string, 0, len(msgs))
	for _, m := range msgs {
		parts = append(parts, m.Content)
	}
	return strings.Join(parts, " ~ ")
}

// truncatedTurnFixture builds a turn whose session has an ACTIVE goal on
// disk, with the per-turn stale-goal archive disabled so the seeded goal
// survives into the turn (the same trick the Phase 12.44 fixture uses).
//
// It returns the agent loop, the turn state, the pipeline, the workspace
// and the cleanup func.
//
// NOTE: it deliberately does NOT call al.SkipGoalArchiveForTest() - that
// helper also disables the finalize hook, which is exactly what the F5
// branch needs to exercise. Only the per-turn stale-goal archive is
// skipped here.
func truncatedTurnFixture(t *testing.T, provider providers.LLMProvider, sessionKey string) (*AgentLoop, *turnState, *Pipeline, string, func()) {
	t.Helper()
	al, agent, cleanup := newTurnCoordTestLoop(t, provider)
	ws := t.TempDir()
	agent.Workspace = ws
	al.skipGoalArchiveOnTurnStart.Store(true)
	pipeline := NewPipeline(al)
	opts := makeTestProcessOpts(sessionKey)
	ts := newTurnState(agent, opts, turnEventScope{
		turnID:  "turn-truncated",
		context: newTurnContext(nil, nil, nil),
	})
	ts.channel = "cli"
	ts.chatID = "test-chat"
	writeActiveGoalInWorkspace(t, ws, sessionKey)
	return al, ts, pipeline, ws, cleanup
}

// shortenRecoveryBackoffs shrinks the same-iteration retry backoff so the
// F5 tests do not sleep for the production 3s/6s/10s schedule.
func shortenRecoveryBackoffs(t *testing.T) {
	t.Helper()
	old := recoveryBackoffDelays
	recoveryBackoffDelays = []time.Duration{40 * time.Millisecond, 40 * time.Millisecond, 40 * time.Millisecond}
	t.Cleanup(func() { recoveryBackoffDelays = old })
}

// ---------------------------------------------------------------------------
// T6 - the three-level sequence: soft -> soft -> hard -> exhausted.
//
// The counter is TURN-level: it must survive an iteration bump, otherwise
// the exhausted branch is unreachable and the turn just spins to the
// iteration cap (the original RC2 symptom).
// ---------------------------------------------------------------------------
func TestTruncatedRecovery_SoftThenHardThenExhausted(t *testing.T) {
	_, agent, cleanup := newTurnCoordTestLoop(t, &simpleConvProvider{})
	defer cleanup()
	ts := newTurnState(agent, makeTestProcessOpts("sk_v1_trunc"), turnEventScope{
		turnID:  "turn-truncated",
		context: newTurnContext(nil, nil, nil),
	})

	ctx := RecoveryContext{
		Phase:        string(GoalPhaseOpen),
		Iteration:    1,
		TextEmpty:    true,
		HasToolCalls: false,
		FinishReason: "length",
	}

	// Step 1 + 2: soft (same iteration).
	for step := 1; step <= 2; step++ {
		action, msg := evaluateRecovery(ts, ctx)
		if action != RecoveryRetrySameIteration {
			t.Fatalf("step %d: action = %v, want RecoveryRetrySameIteration", step, action)
		}
		if !strings.Contains(msg, "output-token limit") {
			t.Errorf("step %d: message must name the output-token limit, got %q", step, msg)
		}
		if strings.Contains(msg, "was empty") {
			t.Errorf("step %d: message must NOT claim the response was empty, got %q", step, msg)
		}
	}

	// Step 3: hard -> bump the iteration, keep the goal.
	action, msg := evaluateRecovery(ts, ctx)
	if action != RecoveryRetryNextIteration {
		t.Fatalf("step 3 (hard): action = %v, want RecoveryRetryNextIteration", action)
	}
	if !strings.Contains(msg, TruncatedResponseHardMessage) {
		t.Errorf("step 3 (hard): message must be the hard variant, got %q", msg)
	}
	if ts.truncatedResponseExhausted {
		t.Error("step 3 (hard): the turn must NOT be exhausted yet")
	}

	// Step 4: exhausted -> archive the goal and end the turn.
	action, msg = evaluateRecovery(ts, ctx)
	if action != RecoveryArchiveGoal {
		t.Fatalf("step 4 (exhausted): action = %v, want RecoveryArchiveGoal", action)
	}
	if msg != "" {
		t.Errorf("step 4 (exhausted): the evaluator must not carry a message (the user-facing one comes from the real archive outcome), got %q", msg)
	}
	if !ts.truncatedResponseExhausted {
		t.Error("step 4 (exhausted): truncatedResponseExhausted must be set")
	}
	if ts.truncatedResponseTurnCount != TruncatedResponseTurnCap {
		t.Errorf("step 4 (exhausted): counter = %d, want %d", ts.truncatedResponseTurnCount, TruncatedResponseTurnCap)
	}
	// The generic empty-response budget must be untouched by this branch.
	if ts.emptyResponseRecoveryCount != 0 {
		t.Errorf("the truncated branch must not touch emptyResponseRecoveryCount, got %d", ts.emptyResponseRecoveryCount)
	}

	// Step 5: the exhausted state is terminal.
	action, _ = evaluateRecovery(ts, ctx)
	if action != RecoveryArchiveGoal {
		t.Fatalf("step 5 (terminal): action = %v, want RecoveryArchiveGoal", action)
	}
}

// T6 (counter scope) - the truncated counter is TURN-level: neither the
// per-iteration reset block nor the handleGoalRecovery entry may zero it.
// A per-iteration counter restarts at 0 on every bump, so the exhausted
// branch could never be reached.
//
// The assert scans the WHOLE file for an assignment to the counter rather
// than a fixed byte window around the reset block: a window would silently
// stop covering the reset once unrelated lines are added nearby.
func TestTruncatedRecovery_CounterIsTurnLevel(t *testing.T) {
	forbidden := []string{
		"truncatedResponseTurnCount = 0",
		"truncatedResponseTurnCount++",
		"truncatedResponseTurnCount = ts.",
	}
	// recovery_goal.go is the ONLY place allowed to touch the counter
	// (it increments it). Every other file must leave it alone.
	scanned := map[string]bool{
		"turn_state.go":                 false,
		"turn_coord.go":                 false,
		"pipeline_llm.go":               false,
		"retry_execute_tool_chain.go":   false,
		"goal_phase_stuck_detection.go": false,
	}
	for name := range scanned {
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		body := string(src)
		for _, needle := range forbidden {
			if strings.Contains(body, needle) {
				t.Errorf("%s must not touch the turn-scoped truncated counter (%q found)", name, needle)
			}
		}
		scanned[name] = true
	}
	// The counter MUST be incremented somewhere, otherwise the ladder in
	// TestTruncatedRecovery_SoftThenHardThenExhausted would be dead code.
	src, err := os.ReadFile("recovery_goal.go")
	if err != nil {
		t.Fatalf("read recovery_goal.go: %v", err)
	}
	if !strings.Contains(string(src), "ts.truncatedResponseTurnCount++") {
		t.Error("recovery_goal.go must increment the turn-scoped truncated counter")
	}
}

// ---------------------------------------------------------------------------
// T6b - the message names the REAL cause, and a response without a
// finish_reason keeps the old behaviour.
// ---------------------------------------------------------------------------
func TestTruncatedRecovery_MessageNamesRealCause(t *testing.T) {
	shortenRecoveryBackoffs(t)
	provider := &truncatedAlwaysProvider{}
	_, ts, pipeline, _, cleanup := truncatedTurnFixture(t, provider, "sk_v1_trunc")
	defer cleanup()

	exec, err := pipeline.SetupTurn(context.Background(), ts)
	if err != nil {
		t.Fatalf("SetupTurn: %v", err)
	}
	if _, err := pipeline.CallLLM(context.Background(), context.Background(), ts, exec, 1); err != nil {
		t.Fatalf("CallLLM: %v", err)
	}

	wires := provider.wires()
	if len(wires) < 2 {
		t.Fatalf("expected at least 2 provider calls (initial + recovery), got %d", len(wires))
	}
	joined := wireContent(wires[1])
	if !strings.Contains(joined, TruncatedResponseRetryMessage) {
		t.Errorf("the recovery message on the wire must be the truncated variant, got %q", joined)
	}
	if strings.Contains(joined, EmptyResponseRecoveryMessage) {
		t.Errorf("the recovery message on the wire must NOT be the empty-response variant, got %q", joined)
	}
}

// T6b (no finish_reason) - an empty response WITHOUT a truncated
// finish_reason keeps the pre-existing behaviour (the empty-response
// message), so the F5 branch cannot change anything for normal providers.
func TestTruncatedRecovery_NoFinishReasonKeepsOldBehaviour(t *testing.T) {
	shortenRecoveryBackoffs(t)
	provider := &recoveryCaptureProvider{
		responses: []*providers.LLMResponse{
			{Content: "", FinishReason: "stop"},
			{Content: "recovered", FinishReason: "stop"},
		},
	}
	_, ts, pipeline, _, cleanup := truncatedTurnFixture(t, provider, "sk_v1_trunc")
	defer cleanup()

	exec, err := pipeline.SetupTurn(context.Background(), ts)
	if err != nil {
		t.Fatalf("SetupTurn: %v", err)
	}
	if _, err := pipeline.CallLLM(context.Background(), context.Background(), ts, exec, 1); err != nil {
		t.Fatalf("CallLLM: %v", err)
	}
	if ts.truncatedResponseTurnCount != 0 {
		t.Errorf("a response without a truncated finish_reason must not touch the truncated counter, got %d", ts.truncatedResponseTurnCount)
	}
}

// ---------------------------------------------------------------------------
// T6c - the exhausted branch archives the goal for the right reason and
// the file is MOVED to memory/goal/archive/ (G1: the aborted goal file
// must leave the active path, otherwise the next set_goal on the same
// session key overwrites the abort trace).
// ---------------------------------------------------------------------------
func TestTruncatedRecovery_ExhaustedArchivesGoalWithRealReason(t *testing.T) {
	shortenRecoveryBackoffs(t)
	provider := &truncatedAlwaysProvider{}
	al, ts, pipeline, ws, cleanup := truncatedTurnFixture(t, provider, "sk_v1_trunc")
	defer cleanup()

	result, err := al.runTurn(context.Background(), ts, pipeline)
	if err != nil {
		t.Fatalf("runTurn: %v", err)
	}
	if result.status == TurnEndStatusError {
		t.Fatalf("turn must not end in error, got %v", result.status)
	}

	store := goal.NewStore(ws)
	activePath := store.GoalPath("sk_v1_trunc")

	// (a) G1: the goal file is MOVED to memory/goal/archive/ — the active
	// path must be gone, otherwise the next set_goal on the same session
	// key overwrites the abort trace (the G1 bug).
	if _, err := os.Stat(activePath); err == nil {
		t.Fatalf("the goal file must NOT stay at the active path %s (G1: it is moved to the archive dir)", activePath)
	}
	archiveMatches, err := filepath.Glob(filepath.Join(ws, "memory", "goal", "archive", "sk_v1_trunc-*.md"))
	if err != nil {
		t.Fatalf("glob archived goal file: %v", err)
	}
	if len(archiveMatches) != 1 {
		t.Fatalf("expected 1 archived goal file, got %d", len(archiveMatches))
	}

	// (b) + (c): the frontmatter carries status: aborted and the real
	// abort reason.
	data, err := os.ReadFile(archiveMatches[0])
	if err != nil {
		t.Fatalf("read archived goal file: %v", err)
	}
	g, err := goal.Parse(archiveMatches[0], data)
	if err != nil {
		t.Fatalf("parse goal file: %v", err)
	}
	if g.Status != goal.StatusAborted {
		t.Errorf("goal status = %q, want %q", g.Status, goal.StatusAborted)
	}
	if g.AbortReason != GoalAbortReasonTruncatedResponse {
		t.Errorf("goal abort_reason = %q, want %q", g.AbortReason, GoalAbortReasonTruncatedResponse)
	}
	if g.AbortReason != "bexhausted:truncated_response" {
		t.Errorf("abort_reason literal = %q, want %q", g.AbortReason, "bexhausted:truncated_response")
	}

	// (d) G1: the file MUST have been moved into memory/goal/archive/ —
	// that is the whole point of the fix (the abort trace must survive
	// the next set_goal on the same session key).
	entries, err := os.ReadDir(filepath.Join(ws, "memory", "goal", "archive"))
	if err != nil {
		t.Fatalf("read archive dir: %v", err)
	}
	found := false
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "sk_v1_trunc") {
			found = true
		}
	}
	if !found {
		t.Errorf("the goal file must be moved into memory/goal/archive/ (G1)")
	}
	// The goal must not be finalized by complete_goal - this is an abort.
	if ts.goalFinalized {
		t.Error("goalFinalized must stay false: the truncated branch aborts the goal, it does not complete it")
	}
}

// ---------------------------------------------------------------------------
// T6d - the HARD step bumps the iteration and carries the message into the
// NEXT iteration, while the goal is kept.
// ---------------------------------------------------------------------------
func TestTruncatedRecovery_HardStepBumpsIterationAndKeepsGoal(t *testing.T) {
	shortenRecoveryBackoffs(t)
	provider := &truncatedAlwaysProvider{}
	al, ts, pipeline, ws, cleanup := truncatedTurnFixture(t, provider, "sk_v1_trunc")
	defer cleanup()

	// The provider only ever answers with an empty+truncated response, so
	// the turn walks the whole ladder: soft -> soft -> hard (bump) ->
	// exhausted (archive).
	if _, err := al.runTurn(context.Background(), ts, pipeline); err != nil {
		t.Fatalf("runTurn: %v", err)
	}

	// G3 (2026-12-17): one truncated response advances the counter by
	// exactly 1, so the ladder is soft -> soft -> hard -> exhausted across
	// FOUR real provider calls (pre-fix the double-count collapsed it into
	// three). The hard message therefore lands on wires[3], not wires[2].
	wires := provider.wires()
	if len(wires) < 4 {
		t.Fatalf("expected at least 4 provider calls (one per ladder event), got %d", len(wires))
	}
	// The message carried into the NEXT iteration must be the HARD variant.
	carried := wireContent(wires[3])
	if !strings.Contains(carried, TruncatedResponseHardMessage) {
		t.Errorf("the hard message must be carried into the next iteration, got %q", carried)
	}
	// The goal was archived at the END of the turn (exhausted), and the
	// archive reason proves the exhausted branch was the one that acted.
	//
	// G1: the aborted goal file is MOVED to memory/goal/archive/, so the
	// active path is gone — read the archived file instead.
	archiveMatches, err := filepath.Glob(filepath.Join(ws, "memory", "goal", "archive", "sk_v1_trunc-*.md"))
	if err != nil {
		t.Fatalf("glob archived goal file: %v", err)
	}
	if len(archiveMatches) != 1 {
		t.Fatalf("expected 1 archived goal file, got %d", len(archiveMatches))
	}
	data, err := os.ReadFile(archiveMatches[0])
	if err != nil {
		t.Fatalf("read archived goal file: %v", err)
	}
	g, err := goal.Parse(archiveMatches[0], data)
	if err != nil {
		t.Fatalf("parse goal file: %v", err)
	}
	if g.AbortReason != GoalAbortReasonTruncatedResponse {
		t.Errorf("the goal must be archived with the truncated reason, got %q", g.AbortReason)
	}
}

// ---------------------------------------------------------------------------
// T9b - site 3 (routeTextOnlyThroughRecovery) sees the finish_reason too:
// an empty+truncated response there must produce the TRUNCATED message,
// not the empty-response one.
// ---------------------------------------------------------------------------
func TestTruncatedRecovery_ToolChainSiteSeesFinishReason(t *testing.T) {
	al, agent, cleanup := newTurnCoordTestLoop(t, &simpleConvProvider{})
	defer cleanup()
	pipeline := NewPipeline(al)
	ts := newTurnState(agent, makeTestProcessOpts("sk_v1_trunc"), turnEventScope{
		turnID:  "turn-truncated",
		context: newTurnContext(nil, nil, nil),
	})

	exec := &turnExecution{
		response: &providers.LLMResponse{Content: "", FinishReason: "length"},
	}
	pipeline.routeTextOnlyThroughRecovery(ts, exec, 1, string(GoalPhaseOpen), "")

	if !strings.Contains(ts.pendingRecoveryMessage, TruncatedResponseRetryMessage) {
		t.Errorf("site 3 must produce the truncated message, got %q", ts.pendingRecoveryMessage)
	}
	if strings.Contains(ts.pendingRecoveryMessage, EmptyResponseRecoveryMessage) {
		t.Errorf("site 3 must NOT produce the empty-response message, got %q", ts.pendingRecoveryMessage)
	}
}

// T9b (nil-safety) - site 3 may run with a nil response; reading
// .FinishReason directly there would panic.
func TestTruncatedRecovery_NilResponseDoesNotPanic(t *testing.T) {
	al, agent, cleanup := newTurnCoordTestLoop(t, &simpleConvProvider{})
	defer cleanup()
	pipeline := NewPipeline(al)
	ts := newTurnState(agent, makeTestProcessOpts("sk_v1_trunc"), turnEventScope{
		turnID:  "turn-truncated",
		context: newTurnContext(nil, nil, nil),
	})

	exec := &turnExecution{response: nil}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a nil response must not panic, got %v", r)
		}
	}()
	pipeline.routeTextOnlyThroughRecovery(ts, exec, 1, string(GoalPhaseOpen), "")
}

// ---------------------------------------------------------------------------
// T11b - the exhausted turn ends with a truthful user-facing message.
// ---------------------------------------------------------------------------
func TestTruncatedRecovery_ExhaustedTurnTellsTheTruth(t *testing.T) {
	shortenRecoveryBackoffs(t)
	provider := &truncatedAlwaysProvider{}
	al, ts, pipeline, _, cleanup := truncatedTurnFixture(t, provider, "sk_v1_trunc")
	defer cleanup()

	result, err := al.runTurn(context.Background(), ts, pipeline)
	if err != nil {
		t.Fatalf("runTurn: %v", err)
	}
	if result.finalContent == "" {
		t.Fatal("the exhausted turn must produce a user-facing message")
	}
	if n := strings.Count(result.finalContent, TruncatedResponseExhaustedMessageArchived); n != 1 {
		t.Errorf("the exhausted message must appear exactly once, got %d occurrences in %q", n, result.finalContent)
	}
	if strings.Contains(result.finalContent, "The model returned an empty response") {
		t.Errorf("the exhausted turn must NOT fall back to the generic empty-response text, got %q", result.finalContent)
	}
}

// ---------------------------------------------------------------------------
// T11c - the message follows the REAL archive outcome (4 variants), and the
// post-final-report iteration stays silent by design.
// ---------------------------------------------------------------------------
func TestTruncatedRecovery_MessageFollowsRealOutcome(t *testing.T) {
	cases := []struct {
		outcome GoalArchiveOutcome
		want    string
	}{
		{GoalArchiveOutcomeArchived, TruncatedResponseExhaustedMessageArchived},
		{GoalArchiveOutcomeFailed, TruncatedResponseExhaustedMessageArchiveFailed},
		{GoalArchiveOutcomeUnknown, TruncatedResponseExhaustedMessageUnknown},
		{GoalArchiveOutcomeNone, TruncatedResponseExhaustedMessageNoGoal},
	}
	for _, tc := range cases {
		got := truncatedResponseExhaustedMessage(tc.outcome)
		if got != tc.want {
			t.Errorf("outcome %q: message = %q, want %q", tc.outcome, got, tc.want)
		}
	}
	// Only the archived variant may claim the goal was archived.
	for _, tc := range cases {
		got := truncatedResponseExhaustedMessage(tc.outcome)
		claimsArchived := strings.Contains(got, "Your goal was archived")
		if tc.outcome == GoalArchiveOutcomeArchived && !claimsArchived {
			t.Errorf("outcome %q: message must state the goal was archived, got %q", tc.outcome, got)
		}
		if tc.outcome != GoalArchiveOutcomeArchived && claimsArchived {
			t.Errorf("outcome %q: message must NOT claim the goal was archived, got %q", tc.outcome, got)
		}
	}
}

// T11c (unknown outcome) - when the goal file EXISTS but cannot be
// parsed, the store returns an error. We then do NOT know whether the
// goal is still active, so the outcome must be "unknown" — saying
// "there was no active goal" would be just as wrong as saying
// "was archived".
//
// This executes the real finalize path (not just the message
// selector), so a mutation that collapses "unknown" into "none" is
// caught.
func TestTruncatedRecovery_UnreadableGoalFileYieldsUnknownOutcome(t *testing.T) {
	_, agent, cleanup := newTurnCoordTestLoop(t, &simpleConvProvider{})
	defer cleanup()
	ws := t.TempDir()
	agent.Workspace = ws

	// A goal file that exists but has broken YAML frontmatter.
	goalDir := filepath.Join(ws, "memory", "goal")
	if err := os.MkdirAll(goalDir, 0o755); err != nil {
		t.Fatalf("mkdir goal dir: %v", err)
	}
	broken := `---
name: [unclosed
status: active
---

# Goal: broken
`
	if err := os.WriteFile(filepath.Join(goalDir, "sk_v1_trunc.md"), []byte(broken), 0o600); err != nil {
		t.Fatalf("write broken goal file: %v", err)
	}

	ts := newTurnState(agent, makeTestProcessOpts("sk_v1_trunc"), turnEventScope{
		turnID:  "turn-truncated",
		context: newTurnContext(nil, nil, nil),
	})

	outcome, err := ts.finalizeGoalOnTurnEndWithCount(GoalAbortReasonTruncatedResponse, 0)
	if err != nil {
		t.Fatalf("finalizeGoalOnTurnEndWithCount returned an error: %v", err)
	}
	if outcome != GoalArchiveOutcomeUnknown {
		t.Errorf("outcome = %q, want %q (the goal file exists but cannot be parsed)", outcome, GoalArchiveOutcomeUnknown)
	}
	if ts.goalArchiveOutcome != GoalArchiveOutcomeUnknown {
		t.Errorf("ts.goalArchiveOutcome = %q, want %q", ts.goalArchiveOutcome, GoalArchiveOutcomeUnknown)
	}
	// The message for that outcome must not claim the goal was archived
	// and must not claim there was no goal.
	msg := truncatedResponseExhaustedMessage(ts.goalArchiveOutcome)
	if strings.Contains(msg, "Your goal was archived") {
		t.Errorf("the unknown outcome must not claim the goal was archived, got %q", msg)
	}
	if strings.Contains(msg, "no active goal to archive") {
		t.Errorf("the unknown outcome must not claim there was no active goal, got %q", msg)
	}
}

// T11c (no goal at all) - no goal file on disk means we KNOW there was
// nothing to archive, so the outcome is "none" (not "unknown").
func TestTruncatedRecovery_MissingGoalFileYieldsNoneOutcome(t *testing.T) {
	_, agent, cleanup := newTurnCoordTestLoop(t, &simpleConvProvider{})
	defer cleanup()
	ws := t.TempDir()
	agent.Workspace = ws

	ts := newTurnState(agent, makeTestProcessOpts("sk_v1_trunc"), turnEventScope{
		turnID:  "turn-truncated",
		context: newTurnContext(nil, nil, nil),
	})

	outcome, err := ts.finalizeGoalOnTurnEndWithCount(GoalAbortReasonTruncatedResponse, 0)
	if err != nil {
		t.Fatalf("finalizeGoalOnTurnEndWithCount returned an error: %v", err)
	}
	if outcome != GoalArchiveOutcomeNone {
		t.Errorf("outcome = %q, want %q (no goal file at all)", outcome, GoalArchiveOutcomeNone)
	}
}

// T11c (write failure) - when the goal file cannot be written, the
// outcome is "failed" and the message must NOT claim the goal was
// archived.
func TestTruncatedRecovery_WriteFailureYieldsFailedOutcome(t *testing.T) {
	_, agent, cleanup := newTurnCoordTestLoop(t, &simpleConvProvider{})
	defer cleanup()
	ws := t.TempDir()
	agent.Workspace = ws
	writeActiveGoalInWorkspace(t, ws, "sk_v1_trunc")

	ts := newTurnState(agent, makeTestProcessOpts("sk_v1_trunc"), turnEventScope{
		turnID:  "turn-truncated",
		context: newTurnContext(nil, nil, nil),
	})

	// Make the goal directory read-only so the atomic write fails.
	goalDir := filepath.Join(ws, "memory", "goal")
	if err := os.Chmod(goalDir, 0o500); err != nil {
		t.Skipf("cannot chmod the goal dir on this filesystem: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(goalDir, 0o755) })

	outcome, err := ts.finalizeGoalOnTurnEndWithCount(GoalAbortReasonTruncatedResponse, 0)
	if err == nil {
		t.Skip("the goal write unexpectedly succeeded (running as a user that bypasses file permissions)")
	}
	if outcome != GoalArchiveOutcomeFailed {
		t.Errorf("outcome = %q, want %q (the goal file could not be written)", outcome, GoalArchiveOutcomeFailed)
	}
	if ts.goalArchiveOutcome != GoalArchiveOutcomeFailed {
		t.Errorf("ts.goalArchiveOutcome = %q, want %q", ts.goalArchiveOutcome, GoalArchiveOutcomeFailed)
	}
	msg := truncatedResponseExhaustedMessage(ts.goalArchiveOutcome)
	if strings.Contains(msg, "Your goal was archived") {
		t.Errorf("the failed outcome must not claim the goal was archived, got %q", msg)
	}
}

// T11c (post-report suppression) - on the post-final-report iteration the
// fallback stays silent by design (the user already got the summary via
// the tool publish).
func TestTruncatedRecovery_PostReportIterationStaysSilent(t *testing.T) {
	al, agent, cleanup := newTurnCoordTestLoop(t, &simpleConvProvider{})
	defer cleanup()
	ts := newTurnState(agent, makeTestProcessOpts("sk_v1_trunc"), turnEventScope{
		turnID:  "turn-truncated",
		context: newTurnContext(nil, nil, nil),
	})
	ts.truncatedResponseExhausted = true
	ts.goalArchiveOutcome = GoalArchiveOutcomeArchived
	ts.postCompleteGoalReportSent = true

	got := al.applyFallbackForEmptyResponse(ts)
	if got != "" {
		t.Errorf("the post-final-report iteration must stay silent, got %q", got)
	}
}

// ---------------------------------------------------------------------------
// T12 - the runtime event carries the provider's finish_reason.
// ---------------------------------------------------------------------------
func TestTruncatedRecovery_RuntimeEventCarriesFinishReason(t *testing.T) {
	fields := map[string]any{}
	appendRuntimeEventPayloadSummary(fields, LLMResponsePayload{
		ContentLen:   0,
		FinishReason: "length",
	})
	got, ok := fields["finish_reason"]
	if !ok {
		t.Fatal("the runtime event must carry a finish_reason field")
	}
	if got != "length" {
		t.Errorf("finish_reason = %v, want %q", got, "length")
	}
}

// ---------------------------------------------------------------------------
// G2 - a response cut off mid-way that STILL carries text must reach the
// user with an explicit truncation notice. F5's retry branch requires
// TextEmpty, so before this fix the partial text was delivered verbatim
// with no warning at all.
// ---------------------------------------------------------------------------

// truncatedWithTextProvider answers EVERY call with a NON-empty response
// whose finish_reason says the provider cut it off - the G2 signature.
type truncatedWithTextProvider struct {
	content string
	mu      sync.Mutex
	calls   int
}

func (p *truncatedWithTextProvider) Chat(
	ctx context.Context,
	messages []providers.Message,
	toolDefs []providers.ToolDefinition,
	model string,
	opts map[string]any,
) (*providers.LLMResponse, error) {
	if isTaskExtractionCall(messages, toolDefs, opts) {
		return &providers.LLMResponse{Content: taskExtractionResponse(messages)}, nil
	}
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	return &providers.LLMResponse{Content: p.content, FinishReason: "length"}, nil
}

func (p *truncatedWithTextProvider) GetDefaultModel() string { return "truncated-text-model" }

// G2 (unit) - withTruncationNotice only fires on a truncated finish reason
// WITH text; empty content (F5's case), a normal stop, and a nil response
// are all left untouched.
func TestWithTruncationNotice_EdgeCases(t *testing.T) {
	if got := withTruncationNotice("", &providers.LLMResponse{FinishReason: "length"}); got != "" {
		t.Errorf("empty content must stay empty (F5 owns it), got %q", got)
	}
	if got := withTruncationNotice("done", &providers.LLMResponse{FinishReason: "stop"}); got != "done" {
		t.Errorf("a stop response must be unchanged, got %q", got)
	}
	if got := withTruncationNotice("done", nil); got != "done" {
		t.Errorf("a nil response must be unchanged, got %q", got)
	}
	got := withTruncationNotice("half", &providers.LLMResponse{FinishReason: "length"})
	if !strings.HasPrefix(got, "half") || !strings.HasSuffix(got, TruncatedResponseNotice) {
		t.Errorf("truncated text must keep the content and gain the notice, got %q", got)
	}
	for _, fr := range []string{"length", "truncated", "max_tokens"} {
		if got := withTruncationNotice("x", &providers.LLMResponse{FinishReason: fr}); !strings.HasSuffix(got, TruncatedResponseNotice) {
			t.Errorf("finish_reason %q must append the notice, got %q", fr, got)
		}
	}
}

// G2 (E2E) - a turn whose direct answer was cut off mid-way delivers the
// partial text WITH the notice appended. This drives the real turn loop,
// so it proves the wiring in pipeline_llm.go, not just the helper.
func TestTruncatedRecovery_TextPresentGetsNotice(t *testing.T) {
	const partial = "Here is the first half of the answer"
	provider := &truncatedWithTextProvider{content: partial}
	al, agent, cleanup := newTurnCoordTestLoop(t, provider)
	defer cleanup()
	agent.Workspace = t.TempDir()
	pipeline := NewPipeline(al)
	ts := newTurnState(agent, makeTestProcessOpts("sk_v1_trunc_text"), turnEventScope{
		turnID:  "turn-truncated-text",
		context: newTurnContext(nil, nil, nil),
	})
	ts.channel = "cli"
	ts.chatID = "test-chat"

	result, err := al.runTurn(context.Background(), ts, pipeline)
	if err != nil {
		t.Fatalf("runTurn: %v", err)
	}
	if !strings.Contains(result.finalContent, partial) {
		t.Errorf("the partial text must be preserved, got %q", result.finalContent)
	}
	if !strings.HasSuffix(result.finalContent, TruncatedResponseNotice) {
		t.Errorf("the cut-off answer must carry the truncation notice, got %q", result.finalContent)
	}
}
