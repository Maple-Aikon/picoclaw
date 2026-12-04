package agent

// PR3 — task A4: phase-boundary detection on the agent side.
//
// Plan A4 (plan §6): "phaseBoundaryJustClosed() — so sanh phase cua
// iteration truoc voi phase hien tai; tra true khi vua roi CHECKPOINT.
// Unit test: set→open, open→checkpoint, checkpoint→open".
//
// WHY the phase transition is the right signal
// --------------------------------------------
// The CHECKPOINT → OPEN transition can only happen when the iteration cap
// grows, and inside a live turn the cap only grows through
// `goal_progress` (turn_state.go FlushPendingExtend) or through
// bumpCapForFinalReportIter — and that one only runs for the
// post-complete_goal final-report iteration, whose phase is POST-FINAL,
// never OPEN.
//
// So "the previous iteration was in CHECKPOINT and this one is in OPEN"
// IS "the previous iteration called goal_progress". No extra bookkeeping
// is needed, and the signal cannot drift from the phase the LLM saw.
//
// WHERE the check runs
// -------------------
// The snapshot is written inside applyPhaseAllowlist, which runs from
// pipeline.CallLLM — i.e. AFTER the top of the iteration body. The
// boundary check therefore has to run at the TOP of the iteration body,
// before CallLLM. At that point the snapshot still holds the previous
// iteration's phase, which is exactly what the check needs.
//
// That is also where plan §5 puts the hook ("dau vong lap iteration,
// NGAY SAU checkpoint vua dong").

import "testing"

// phaseBoundaryTestState builds a turnState with the given iteration and
// a snapshot of the given phase.
func phaseBoundaryTestState(t *testing.T, iteration int, snapPhase GoalPhase, snapIter int) *turnState {
	t.Helper()
	_, agent, workspace := newPhaseTestLoop(t)
	ts := newPhaseTestTurnState(agent, "phase-boundary-test", workspace)
	ts.iteration = iteration
	ts.lastGoalPhase = snapPhase
	ts.lastGoalPhaseIter = snapIter
	return ts
}

func TestTurnState_PhaseBoundaryJustClosed(t *testing.T) {
	t.Run("set→open: không fire (chưa có segment nào để đóng)", func(t *testing.T) {
		// iteration 1: SET, iteration 2: OPEN
		ts := phaseBoundaryTestState(t, 2, GoalPhaseSet, 1)
		if ts.phaseBoundaryJustClosed() {
			t.Fatalf("set→open must not fire a phase boundary")
		}
	})

	t.Run("open→checkpoint: không fire (vừa đi vào checkpoint, chưa đóng phase)", func(t *testing.T) {
		// iteration 2: OPEN, iteration 3: CHECKPOINT
		ts := phaseBoundaryTestState(t, 3, GoalPhaseOpen, 2)
		if ts.phaseBoundaryJustClosed() {
			t.Fatalf("open→checkpoint must not fire a phase boundary")
		}
	})

	t.Run("checkpoint→open: FIRE (đây là ranh giới phase)", func(t *testing.T) {
		// iteration 3: CHECKPOINT, iteration 4: OPEN
		ts := phaseBoundaryTestState(t, 4, GoalPhaseCheckpoint, 3)
		if !ts.phaseBoundaryJustClosed() {
			t.Fatalf("checkpoint→open must fire a phase boundary")
		}
	})

	t.Run("checkpoint→final: không fire (turn kết thúc, tail vẫn sống)", func(t *testing.T) {
		// iteration 3: CHECKPOINT, iteration 4: FINAL
		ts := phaseBoundaryTestState(t, 4, GoalPhaseCheckpoint, 3)
		if ts.phaseBoundaryClosedTransition(GoalPhaseFinal) {
			t.Fatalf("checkpoint→final must not fire a phase boundary")
		}
	})

	t.Run("checkpoint→open nhưng cùng iteration: không fire", func(t *testing.T) {
		// A phase change inside the SAME iteration is not a boundary —
		// the boundary is crossed between two iterations.
		ts := phaseBoundaryTestState(t, 4, GoalPhaseCheckpoint, 4)
		if ts.phaseBoundaryJustClosed() {
			t.Fatalf("same-iteration snapshot must not fire a phase boundary")
		}
	})

	t.Run("chưa có snapshot nào: không fire", func(t *testing.T) {
		ts := phaseBoundaryTestState(t, 1, GoalPhase(""), 0)
		if ts.phaseBoundaryJustClosed() {
			t.Fatalf("no snapshot must not fire a phase boundary")
		}
	})

	t.Run("nil turnState: không panic", func(t *testing.T) {
		var ts *turnState
		if ts.phaseBoundaryJustClosed() {
			t.Fatalf("nil turnState must not fire a phase boundary")
		}
	})
}

func TestTurnState_PhaseBoundaryClosedTransition(t *testing.T) {
	t.Run("phase hiện tại OPEN + snapshot CHECKPOINT → fire", func(t *testing.T) {
		ts := phaseBoundaryTestState(t, 4, GoalPhaseCheckpoint, 3)
		if !ts.phaseBoundaryClosedTransition(GoalPhaseOpen) {
			t.Fatalf("expected the boundary transition to fire")
		}
	})

	t.Run("phase hiện tại SET → không fire", func(t *testing.T) {
		ts := phaseBoundaryTestState(t, 4, GoalPhaseCheckpoint, 3)
		if ts.phaseBoundaryClosedTransition(GoalPhaseSet) {
			t.Fatalf("SET phase must not fire a phase boundary")
		}
	})

	t.Run("phase hiện tại CHECKPOINT → không fire", func(t *testing.T) {
		ts := phaseBoundaryTestState(t, 4, GoalPhaseCheckpoint, 3)
		if ts.phaseBoundaryClosedTransition(GoalPhaseCheckpoint) {
			t.Fatalf("CHECKPOINT phase must not fire a phase boundary")
		}
	})
}

// TestTurnState_SnapshotGoalPhase_WrittenByApplyPhaseAllowlist checks the
// wiring: the snapshot must be written by applyPhaseAllowlist, because
// that is the single place where the phase is computed for the wire.
func TestTurnState_SnapshotGoalPhase_WrittenByApplyPhaseAllowlist(t *testing.T) {
	_, agent, workspace := newPhaseTestLoop(t)
	ts := newPhaseTestTurnState(agent, "phase-boundary-snapshot", workspace)
	ts.iteration = 7

	// applyPhaseAllowlist returns early when the tool registry is nil, so
	// the snapshot must be taken before that guard.
	ts.applyPhaseAllowlist(GoalPhaseCheckpoint)

	ts.mu.RLock()
	gotPhase := ts.lastGoalPhase
	gotIter := ts.lastGoalPhaseIter
	ts.mu.RUnlock()

	if gotPhase != GoalPhaseCheckpoint {
		t.Fatalf("snapshot phase = %q, want %q", gotPhase, GoalPhaseCheckpoint)
	}
	if gotIter != 7 {
		t.Fatalf("snapshot iteration = %d, want 7", gotIter)
	}
}
