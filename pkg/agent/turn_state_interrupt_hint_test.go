package agent

import (
	"context"
	"strings"
	"testing"

	"github.com/sipeed/picoclaw/pkg/providers"
)

// rc1FakeInterruptMarker is the literal text of the bogus user-role
// instruction that was injected onto the wire by the recovery-rebuild path
// even when no interrupt was ever requested (root cause RC1).
const rc1FakeInterruptMarker = "Interrupt requested"

// captureRecoveryWire drives one turn whose FIRST provider response is
// empty, which is the trigger for the same-iteration goal-recovery path.
//
// The recovery path rebuilds `exec.callMessages` and calls the provider a
// second time — that second call is exactly where the bogus
// "Interrupt requested" instruction used to leak. The returned slices are
// the messages ACTUALLY sent to the provider (wire level), not helper
// return values.
//
// beforeFirstCall (optional) runs right after the first provider call is
// captured — used to request a REAL graceful interrupt in the middle of the
// turn, so the second (recovery) call observes it.
func captureWire(t *testing.T, beforeCall, beforeFirstCall func(ts *turnState)) [][]providers.Message {
	t.Helper()

	var captured [][]providers.Message
	calls := 0
	var ts *turnState
	provider := &recoveryCaptureProvider{
		onChat: func(msgs []providers.Message) {
			captured = append(captured, append([]providers.Message{}, msgs...))
			calls++
			if calls == 1 && beforeFirstCall != nil {
				beforeFirstCall(ts)
			}
		},
		responses: []*providers.LLMResponse{
			{Content: "", FinishReason: "stop"},
			{Content: "recovered response", FinishReason: "stop"},
		},
	}

	al, agent, cleanup := newTurnCoordTestLoop(t, provider)
	t.Cleanup(cleanup)

	pipeline := NewPipeline(al)
	ws := t.TempDir()
	agent.Workspace = ws
	ts = newTurnState(agent, makeTestProcessOpts("test-session"), turnEventScope{
		turnID:  "turn-1",
		context: newTurnContext(nil, nil, nil),
	})
	ts.iterationCap = 10
	ts.setIteration(2)

	exec, err := pipeline.SetupTurn(context.Background(), ts)
	if err != nil {
		t.Fatalf("SetupTurn: %v", err)
	}
	writeActiveGoalInWorkspace(t, ws, "test-session")

	if beforeCall != nil {
		beforeCall(ts)
	}

	if _, err := pipeline.CallLLM(context.Background(), context.Background(), ts, exec, 1); err != nil {
		t.Fatalf("CallLLM: %v", err)
	}

	return captured
}

func captureRecoveryWire(t *testing.T, beforeFirstCall func(ts *turnState)) [][]providers.Message {
	t.Helper()

	captured := captureWire(t, nil, beforeFirstCall)
	if len(captured) < 2 {
		t.Fatalf("expected at least 2 provider calls (initial + recovery retry), got %d", len(captured))
	}
	return captured
}

// T1 — no graceful interrupt was ever requested in this turn ⇒ the recovery
// rebuild path must NOT put an "Interrupt requested" instruction on the wire.
//
// Before the fix this FAILS: interruptHintMessage() discarded the boolean
// returned by gracefulInterruptRequested(), so it ALWAYS returned a non-empty
// user message, which the recovery-rebuild call site appended unconditionally.
func TestInterruptHint_NotInjectedWhenNoRealInterrupt(t *testing.T) {
	captured := captureRecoveryWire(t, nil)

	for i, m := range captured[1] {
		if strings.Contains(m.Content, rc1FakeInterruptMarker) {
			t.Fatalf("bogus interrupt instruction leaked onto the wire at message %d: role=%q content=%q",
				i, m.Role, m.Content)
		}
	}
}

// T4 — a REAL graceful interrupt was requested mid-turn ⇒ the hint must STILL
// appear on the wire (regression guard for "fix" that silently drops the hint).
//
// The interrupt is requested from inside the first provider call so that
// `exec.gracefulTerminal` (captured once, before the LLM call) stays false —
// otherwise the whole recovery path is skipped and there is no second call to
// assert on.
func TestInterruptHint_StillInjectedWhenRealInterrupt(t *testing.T) {
	captured := captureRecoveryWire(t, func(ts *turnState) {
		if !ts.requestGracefulInterrupt("user pressed stop") {
			t.Errorf("requestGracefulInterrupt returned false")
		}
	})

	found := false
	for _, m := range captured[1] {
		if strings.Contains(m.Content, rc1FakeInterruptMarker) {
			found = true
			if m.Role != "user" {
				t.Errorf("interrupt hint role = %q, want \"user\"", m.Role)
			}
			if !strings.Contains(m.Content, "user pressed stop") {
				t.Errorf("interrupt hint lost the requested hint text: %q", m.Content)
			}
		}
	}
	if !found {
		t.Fatalf("expected the interrupt hint on the wire after a real interrupt; got %v", captured[1])
	}
}

// T4b — a REAL graceful interrupt was requested BEFORE the LLM call ⇒ the
// hint must reach the wire of the FIRST (and only) provider call.
//
// This is the case that pins the "not consumed" semantics of the fix: at that
// point the pipeline has already called markGracefulTerminalUsed(), so an
// accessor that folds `!gracefulTerminalUsed` (i.e. the consumed getter
// gracefulInterruptRequested()) would report "no interrupt" and the hint
// would silently vanish from the wire.
//
// With exec.gracefulTerminal == true the recovery path is skipped (the
// turn stops instead of retrying), so exactly ONE provider call is expected.
func TestInterruptHint_StillInjectedWhenInterruptRequestedBeforeCall(t *testing.T) {
	captured := captureWire(t, func(ts *turnState) {
		if !ts.requestGracefulInterrupt("user pressed stop") {
			t.Errorf("requestGracefulInterrupt returned false")
		}
	}, nil)

	if len(captured) != 1 {
		t.Fatalf("expected exactly 1 provider call (graceful terminal skips recovery), got %d", len(captured))
	}

	found := false
	for _, m := range captured[0] {
		if strings.Contains(m.Content, rc1FakeInterruptMarker) {
			found = true
			if m.Role != "user" {
				t.Errorf("interrupt hint role = %q, want \"user\"", m.Role)
			}
			if !strings.Contains(m.Content, "user pressed stop") {
				t.Errorf("interrupt hint lost the requested hint text: %q", m.Content)
			}
		}
	}
	if !found {
		t.Fatalf("expected the interrupt hint on the first provider call after a real interrupt; got %v", captured[0])
	}
}

// T5b — shape of the message that reaches the wire.
//
// Sub-case A (no interrupt): every message on the recovery wire must be a
// REAL message. A zero-value providers.Message{} (Role == "") means the
// append site is missing the `msg.Content != ""` guard (writer-without-guard).
//
// Sub-case B (real interrupt): the hint must be a well-formed user message
// with non-empty content, and must not be the generic "model returned an
// empty response" fallback text.
func TestInterruptHint_WireMessageShape(t *testing.T) {
	t.Run("no interrupt ⇒ no zero-value message on the wire", func(t *testing.T) {
		captured := captureRecoveryWire(t, nil)

		for i, m := range captured[1] {
			if m.Role == "" {
				t.Fatalf("wire message %d is a zero-value providers.Message (Role==\"\") ⇒ the append site is missing the `msg.Content != \"\"` guard: content=%q",
					i, m.Content)
			}
		}
	})

	t.Run("real interrupt ⇒ hint is a well-formed user message", func(t *testing.T) {
		captured := captureRecoveryWire(t, func(ts *turnState) {
			ts.requestGracefulInterrupt("user pressed stop")
		})

		var hint *providers.Message
		for i := range captured[1] {
			if strings.Contains(captured[1][i].Content, rc1FakeInterruptMarker) {
				hint = &captured[1][i]
				break
			}
		}
		if hint == nil {
			t.Fatalf("expected the interrupt hint on the wire; got %v", captured[1])
		}
		if hint.Role != "user" {
			t.Errorf("hint role = %q, want \"user\"", hint.Role)
		}
		if strings.TrimSpace(hint.Content) == "" {
			t.Errorf("hint content is empty")
		}
		if strings.Contains(hint.Content, "The model returned an empty response") {
			t.Errorf("hint content must not be the generic empty-response fallback: %q", hint.Content)
		}
	})
}
