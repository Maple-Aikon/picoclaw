package agent

// Goal-phase-aware tool allowlist wiring (Delivery Phase 4 of the goal
// lifecycle plan; see plan §3.7 / §4 for the design rationale).
//
// Per-turn lifecycle tools (`set_goal`, `view_goal`, `goal_progress`,
// `complete_goal`) must be visible to the LLM at the right moments only.
// The 3 phases are:
//
//   GoalPhaseLock       — no active goal on the session. LLM must call
//                          set_goal before any other tool. Enforced by
//                          restrict the allowlist to {set_goal}.
//   GoalPhaseOpen       — active goal exists, iterationCap NOT reached.
//                          LLM can use view_goal + complete_goal + the
//                          normal base tools. set_goal is suppressed to
//                          prevent silent in-turn goal replacement.
//   GoalPhaseCheckpoint — active goal exists AND iterationCap reached
//                          but not yet at the absolute ceiling. LLM is
//                          forced toward goal_progress (extend) or
//                          complete_goal (finalize).
//
// These helpers turn that policy into a per-iteration `Tools.SetAllowlist`
// call. Phase 5+ (BoundedRetry) and Phase 6 (forceFinalGoalProgress)
// stack on top — Phase 4 keeps its scope narrow to the per-iteration
// allowlist recomputation.

import (
	"log"

	"github.com/sipeed/picoclaw/pkg/agent/goal"
)

// hasGoal reports whether this turn's session has an active goal on disk.
//
// Semantics:
//   - missing goal file → false (callers should classify as GoalPhaseLock)
//   - completed/archived goal → false (the LLM must set a fresh goal)
//   - active goal → true
//
// Errors reading the store are treated as "no active goal" — fail-closed
// means the LLM is forced through set_goal, which is the safer side of
// the trade-off when persistence is broken.
func (ts *turnState) hasGoal() bool {
	if ts == nil {
		return false
	}
	if ts.sessionKey == "" || ts.workspace == "" {
		return false
	}
	store := goal.NewStore(ts.workspace)
	g, err := store.Read(ts.sessionKey)
	if err != nil || g == nil {
		log.Printf(
			"DEBUG[12.16] hasGoal session=%s workspace=%s result=NO (err=%v g=%v)",
			ts.sessionKey,
			ts.workspace,
			err,
			g,
		)
		return false
	}
	isActive := g.Status == goal.StatusActive
	log.Printf("DEBUG[12.16] hasGoal session=%s name=%s status=%s active=%v", ts.sessionKey, g.Name, g.Status, isActive)
	return isActive
}

// iterationCapFinalized returns true when this turn has hit the iteration
// cap. Phase 10 collapsed the previous Tier 2 / Tier 3 distinction — since
// extend_turn_iteration was removed, the iteration cap is effectively
// constant per turn (equal to agent.MaxIterations) unless goal_progress
// self-extends (Phase 10.1). Once iteration >= iterationCap, the goal
// phase classifier narrows to GoalPhaseCheckpoint, which surfaces only
// the goal lifecycle tools (goal_progress + complete_goal). The LLM can
// either self-extend the cap via goal_progress or finalize the goal via
// complete_goal (which triggers Phase 12.7 final-report iter). Phase 12.8
// removed the legacy Tier 3 force-wrap (toolLimitHintMessage + tool
// stripping); if the LLM is text-only at GoalPhaseCheckpoint, Phase 12
// text-only recovery fires (soft → hard → archive).
func (ts *turnState) iterationCapFinalized() bool {
	if ts == nil {
		return false
	}
	return ts.iteration >= ts.iterationCap
}

// currentGoalPhase classifies the turn into one of the 4 goal phases
// (Phase 11 redesign: set / open / checkpoint / final). Delegates to the
// package-level ResolveGoalPhase classifier so per-turn wiring and the
// test-only classifier stay in lockstep.
//
// Edge cases (Phase 11):
//   - no agent / no workspace / no sessionKey → GoalPhaseSet (fail-closed)
//   - hasGoal == false → GoalPhaseSet (LLM must seed per-turn goal)
//   - goalFinalized flag set → GoalPhaseFinal
//   - iter >= MaxIterationsCap → GoalPhaseFinal (Phase 12.30: was
//     `iterationCap >= MaxIterationsCap` — the cap variable is mutable
//     via goal_progress self-extend, comparing it makes FINAL fire too
//     early. Compare the iter index instead.)
//   - iter >= iterationCap (but iterCap < ceiling) → GoalPhaseCheckpoint
//   - otherwise → GoalPhaseOpen
func (ts *turnState) currentGoalPhase() GoalPhase {
	if ts == nil || ts.agent == nil {
		return GoalPhaseSet
	}
	// Test-only escape hatch: AgentInstance.PhaseOverrideForTest forces a
	// specific phase. Used by tests that need a specific phase (e.g.
	// GoalPhaseOpen) at iter 1 without driving a set_goal preamble. See
	// pkg/agent/instance.go for the field contract.
	if ts.agent.PhaseOverrideForTest != "" {
		log.Printf(
			"DEBUG[12.16] currentGoalPhase session=%s phaseOverride=%s",
			ts.sessionKey,
			ts.agent.PhaseOverrideForTest,
		)
		return GoalPhase(ts.agent.PhaseOverrideForTest)
	}
	// Phase 12.47 (E3): goal finalized → POST-FINAL, stable until end of
	// turn. No `!postCompleteGoalReportSent` guard — the phase must not
	// oscillate back to Final after the post-body marker flips sent=true
	// (turn-end telemetry/metrics read the phase consistently). Read the
	// field directly (no shouldEmitPostCompleteGoalReport — it locks ts.mu,
	// R4). Single-goroutine turn loop → no race (P4/E4).
	if ts.goalFinalized {
		return GoalPhasePostFinal
	}
	hasG := ts.hasGoal()
	resolved := ResolveGoalPhase(
		hasG,
		ts.iteration,
		ts.iterationCap,
		ts.maxIterationsCap,
		ts.goalFinalized,
	)
	log.Printf(
		"DEBUG[12.16] currentGoalPhase session=%s hasGoal=%v iter=%d iterCap=%d maxCap=%d goalFinalized=%v -> %s",
		ts.sessionKey,
		hasG,
		ts.iteration,
		ts.iterationCap,
		ts.maxIterationsCap,
		ts.goalFinalized,
		resolved,
	)
	return resolved
}

// applyPhaseAllowlist recomputes the tool allowlist for the given phase
// and pushes it onto the underlying ToolRegistry via SetAllowlist. The
// resolver is `resolveAgentToolAllowlistWithPhase` (Phase 3), which
// returns the fully-qualified names of every tool the LLM should see.
//
// Callers must invoke this once per iteration, BEFORE the LLM call,
// so that ToProviderDefs() reflects the phase-appropriate set. Calling
// it with phase == GoalPhase("") or unknown falls through to base-only
// (the safest degrade).
//
// PR3 (task A4): this is also where the goal phase is snapshotted, so
// phaseBoundaryJustClosed() can compare the phase of the previous
// iteration with the current one. The snapshot is taken HERE because this
// is the single place where the phase is computed for the wire — a
// snapshot taken anywhere else could drift from the phase the LLM saw.
func (ts *turnState) applyPhaseAllowlist(phase GoalPhase) {
	if ts == nil {
		return
	}
	// PR3 (task A4): snapshot the phase BEFORE the tool-registry guard, so
	// the snapshot never depends on whether the registry is wired up. The
	// snapshot is about the phase, not about the allowlist.
	ts.snapshotGoalPhase(phase)
	if ts.agent == nil || ts.agent.Tools == nil {
		return
	}
	allowlist := resolveAgentToolAllowlistWithPhase(ts.agent.Definition, phase)
	// Phase 12.5: tell the registry which goal phase is active so per-phase
	// rules inside toolAllowedLocked (e.g. suppress discovery-tool exemption
	// at GoalPhaseSet / GoalPhaseFinal) take effect. Without this, the
	// strict-single-tool allowlist at iter 1 would still show
	// tool_search_tool_bm25 because the unconditional discovery bypass rule
	// would override it. Threading phase here is the only call site that
	// knows the active GoalPhase at allowlist time.
	//
	// P1 (plan checkpoint-misfire-fix, "Concurrency (P1)"): the allowlist and
	// the phase are written in ONE locked operation (SetPhaseAllowlist).
	// SetAllowlist() CLEARS the phase, so the previous two-call sequence
	// (SetAllowlist → SetPhase) left a window in which the registry held
	// CHECKPOINT's allowlist with phase="" — a state matching neither phase.
	// Harmless while the projection was phase-INDEPENDENT; after P1 the
	// projection IS phase-dependent, so a concurrent reader could be handed
	// the WRONG tool set.
	//
	// MEASURED 2026-11-11 (after lever (b), commit 3da55983): the mixed
	// state does NOT narrow the WIRE — phase "" lands in the
	// full-registry branch of projectToolLocked, so the model still sees
	// the whole registry (6/6 in the probe registry). What the window
	// actually corrupts is the GATE: toolAllowedLocked reads the stale
	// allowlist with no phase left to correct it, so an OPEN turn is
	// gated down to CHECKPOINT's 2 lifecycle tools and loses its domain
	// tools (read_file/exec). The one-lock write is what keeps the two
	// fields consistent.
	ts.agent.Tools.SetPhaseAllowlist(allowlist, string(phase))
}

// snapshotGoalPhase records the goal phase of the iteration that is
// about to talk to the LLM.
//
// PR3 (task A4). The snapshot is the "previous phase" side of the
// phase-boundary comparison. It is written from applyPhaseAllowlist, the
// single place where the phase is computed for the wire, so the snapshot
// can never disagree with the phase the LLM actually saw.
//
// The iteration is recorded alongside the phase so that a phase change
// inside the SAME iteration is distinguishable from a phase change that
// happened in an earlier one.
func (ts *turnState) snapshotGoalPhase(phase GoalPhase) {
	if ts == nil {
		return
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.lastGoalPhase = phase
	ts.lastGoalPhaseIter = ts.iteration
}

// phaseBoundaryJustClosed reports whether the turn just left the
// CHECKPOINT phase for the OPEN phase — the moment a goal-phase segment
// becomes eligible for compaction.
//
// PR3 (task A4), plan §5 conditions 1 and 2:
//
//  1. ts.currentGoalPhase() == GoalPhaseOpen (just left CHECKPOINT)
//  2. ts.phaseBoundaryJustClosed() — the previous iteration was in
//     CHECKPOINT
//
// The CHECKPOINT → OPEN transition is the signal because that is exactly
// what `goal_progress` does: it extends the iteration cap, so the
// resolver (`ResolveGoalPhase`) stops reporting CHECKPOINT and starts
// reporting OPEN again. The phase segment that just closed is the context
// of the phase that ended, and the next iteration is the first one that
// does not need it any more.
//
// Why the comparison is strict:
//
//   - SET → OPEN is the transition that OPENS the first phase. There is
//     no segment to close yet, so it must NOT fire.
//   - OPEN → CHECKPOINT is the transition INTO the checkpoint. The
//     checkpoint phase is still live, so there is nothing to close.
//   - CHECKPOINT → OPEN is the only transition that closes a phase.
//   - CHECKPOINT → FINAL / POST-FINAL ends the turn; no compaction
//     follows, and the tail is still live.
//
// A phase change that is NOT one of these (for example OPEN → FINAL when
// the ceiling is reached) does not fire either: the segment would still
// contain the live turn.
//
// The snapshot must come from a strictly earlier iteration. A phase
// change inside the same iteration is not a boundary — the boundary is
// crossed between two iterations.
func (ts *turnState) phaseBoundaryJustClosed() bool {
	if ts == nil {
		return false
	}
	ts.mu.RLock()
	prevPhase := ts.lastGoalPhase
	prevIter := ts.lastGoalPhaseIter
	curIter := ts.iteration
	ts.mu.RUnlock()

	// No snapshot yet: the first iteration of the turn has no previous
	// phase to compare against.
	if prevIter == 0 || curIter == 0 {
		return false
	}
	// The snapshot must belong to an EARLIER iteration.
	if prevIter >= curIter {
		return false
	}
	if prevPhase != GoalPhaseCheckpoint {
		return false
	}
	// The current phase is resolved by the caller (currentGoalPhase) —
	// this function only reports the "was CHECKPOINT" side, because the
	// "is OPEN now" side depends on the goal store and must not be read
	// twice.
	return true
}

// phaseBoundaryClosedTransition reports the CHECKPOINT → OPEN boundary
// as a pair, so the caller can apply plan §5 condition 1 (the phase is
// OPEN right now) without resolving the phase a second time.
//
// It returns (true, true) when the previous iteration was in CHECKPOINT
// and the current phase is OPEN — the exact moment a phase segment
// becomes eligible for compaction.
func (ts *turnState) phaseBoundaryClosedTransition(currentPhase GoalPhase) bool {
	if currentPhase != GoalPhaseOpen {
		return false
	}
	return ts.phaseBoundaryJustClosed()
}
