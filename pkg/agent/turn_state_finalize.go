package agent

import (
	"errors"
	"log"
	"time"

	"github.com/sipeed/picoclaw/pkg/agent/goal"
	"github.com/sipeed/picoclaw/pkg/logger"
)

// GoalAbortReason values for ts.finalizeGoalOnTurnEnd. These appear in the
// persisted Goal.AbortReason field and in the Telegram alert so the user
// can later inspect why an in-flight goal was force-archived.
const (
	GoalAbortReasonRunTurnPanic = "runTurn_panic"
	GoalAbortReasonToolPanic    = "tool_panic"
	GoalAbortReasonBexhausted   = "bexhausted" // suffix appended with loop name, e.g. "bexhausted:hook_replay"
	GoalAbortReasonUserAbort    = "user_abort"
	// GoalAbortReasonTruncatedResponse (F5) — the response was cut off by
	// the output-token limit over and over, so the goal was archived. Kept
	// distinct from the generic "bexhausted:goal_recovery" so the real
	// cause is readable from the archived goal file.
	GoalAbortReasonTruncatedResponse = GoalAbortReasonBexhausted + ":truncated_response"
)

// GoalArchiveOutcome is the REAL result of trying to archive the goal.
//
// A nil error from finalizeGoalOnTurnEndWithCount does NOT mean "archived":
// the function returns nil for every no-op path too (no workspace, no
// session key, test escape hatch, no goal file, goal not active). Telling
// the user "your goal was archived" on those paths would be a lie, so the
// outcome is tracked explicitly and the user-facing message is chosen from
// it.
type GoalArchiveOutcome string

const (
	// GoalArchiveOutcomeNone — nothing was archived, and we KNOW there was
	// nothing to archive (no goal file, or the goal was not active).
	GoalArchiveOutcomeNone GoalArchiveOutcome = "none"
	// GoalArchiveOutcomeArchived — the goal file was written with
	// status=aborted. This is the only outcome that justifies telling the
	// user "your goal was archived".
	GoalArchiveOutcomeArchived GoalArchiveOutcome = "archived"
	// GoalArchiveOutcomeFailed — writing the goal file failed, so the goal
	// was NOT archived and may still be active.
	GoalArchiveOutcomeFailed GoalArchiveOutcome = "failed"
	// GoalArchiveOutcomeUnknown — the goal file exists but could not be
	// read/parsed, so we do NOT know whether the goal is still active.
	// Distinct from "none" (where we know there was no active goal).
	GoalArchiveOutcomeUnknown GoalArchiveOutcome = "unknown"
)

// finalizeGoalOnTurnEnd is the single source of truth (Phase 6 Hook 1 —
// plan §8.3) for force-archiving an in-flight goal when the agent loop
// cannot recover. It is invoked from 4 trigger points:
//
//	Hook 1: this method (called by Hooks 2/3/4 below)
//	Hook 2: defer recover() in runTurn — panic safety net
//	Hook 3: BoundedRetry.OnExhausted callback in handleHookReplay
//	Hook 4: handleToolPanic — recovery inside pipeline_execute tool loop
//
// finalizeGoalOnTurnEnd is a no-op (returns nil) when:
//   - ts.agent has no Workspace (tests / non-persistent mode)
//   - the current goal is not active (already completed/archived/aborted)
//   - the goal has been deleted from disk between read and write
//
// On success it writes the goal back to disk with StatusAborted +
// AbortedAt + AbortReason, and emits an InfoCF log line for observability.
// The Telegram alert is emitted separately by the caller (so each hook
// can attach its own contextual payload).
//
// This method is idempotent — calling it multiple times on the same goal
// does NOT bump AbortedAt past the first invocation; subsequent calls
// return nil silently because the goal is already in StatusAborted state.
// finalizeGoalOnTurnEnd is the legacy entry point (Phase 12.53a: kept for
// the 6 non-stuck call sites — panic, hook replay, goal recovery, tool
// panic). It archives WITHOUT persisting a stuck attempt count; phase-stuck
// archive paths (finalizePhaseStuckArchive) use
// finalizeGoalOnTurnEndWithCount so a later turn can render the true
// "failed N attempt(s)" count.
func (ts *turnState) finalizeGoalOnTurnEnd(reason string) error {
	_, err := ts.finalizeGoalOnTurnEndWithCount(reason, 0)
	return err
}

// finalizeGoalOnTurnEndWithCount is the shared implementation. count is the
// real phase-stuck attempt count to persist into Goal.StuckAttemptCount;
// 0 means "not a phase-stuck archive" and leaves the field untouched
// (omitempty → key absent on disk).
//
// It returns the REAL outcome of the archive attempt (GoalArchiveOutcome)
// next to the error, and records it on ts.goalArchiveOutcome so callers
// can tell "the goal was archived" apart from "there was nothing to
// archive" or "we could not read the goal file".
func (ts *turnState) finalizeGoalOnTurnEndWithCount(reason string, count int) (GoalArchiveOutcome, error) {
	if ts == nil || ts.agent == nil {
		return GoalArchiveOutcomeNone, nil
	}
	if ts.agent.Workspace == "" {
		return GoalArchiveOutcomeNone, nil
	}

	// Test-only escape hatch: see AgentLoop.SkipGoalArchiveForTest. Tests
	// that pre-seed an active goal file before runAgentLoop need finalize
	// to be a no-op too, otherwise BoundedRetry goal-recovery's OnExhausted
	// (Phase 12.11) archives the seed mid-test. Production callers leave
	// this false; this branch is unreachable.
	if ts.agent.SkipGoalArchiveForTest {
		return GoalArchiveOutcomeNone, nil
	}

	store := goal.NewStore(ts.agent.Workspace)
	sessionKey := ts.sessionKey
	if sessionKey == "" {
		return GoalArchiveOutcomeNone, nil
	}

	g, err := store.Read(sessionKey)
	if err != nil {
		// The goal file exists but could NOT be read/parsed (a missing
		// file returns (nil, nil) from the store, so it never lands
		// here). We do NOT know whether the goal is still active, so the
		// outcome is "unknown" — not "none".
		logger.DebugCF("agent", "finalizeGoalOnTurnEnd: goal file unreadable",
			map[string]any{"session": sessionKey, "reason": reason, "error": err.Error()})
		ts.recordGoalArchiveOutcome(GoalArchiveOutcomeUnknown)
		return GoalArchiveOutcomeUnknown, nil //nolint:nilerr // the read error is logged; there is nothing to archive
	}
	if g == nil {
		ts.recordGoalArchiveOutcome(GoalArchiveOutcomeNone)
		return GoalArchiveOutcomeNone, nil
	}
	if g.Status != goal.StatusActive {
		// Already finalized (completed/archived/aborted) — idempotent no-op.
		logger.DebugCF("agent", "finalizeGoalOnTurnEnd: goal already non-active, no archive needed",
			map[string]any{
				"session": sessionKey,
				"name":    g.Name,
				"status":  string(g.Status),
				"reason":  reason,
			})
		ts.recordGoalArchiveOutcome(GoalArchiveOutcomeNone)
		return GoalArchiveOutcomeNone, nil
	}

	now := time.Now().UTC()
	g.Status = goal.StatusAborted
	g.AbortedAt = &now
	g.AbortReason = reason
	g.UpdatedAt = now
	if count > 0 {
		g.StuckAttemptCount = count
	}

	if err := store.Write(sessionKey, g); err != nil {
		logger.WarnCF("agent", "finalizeGoalOnTurnEnd: write failed",
			map[string]any{
				"session": sessionKey,
				"name":    g.Name,
				"reason":  reason,
				"error":   err.Error(),
			})
		ts.recordGoalArchiveOutcome(GoalArchiveOutcomeFailed)
		return GoalArchiveOutcomeFailed, err
	}

	// G1: move the aborted goal file into the archive directory, exactly
	// like complete_goal does (goal/tools.go: Write → Archive).
	//
	// Why this matters: Store.Write OVERWRITES memory/goal/<session>.md.
	// Without the Archive step the aborted file stays in the active dir,
	// and the next set_goal on the same session key overwrites it with a
	// brand-new Goal — taking abort_reason, aborted_at and the whole
	// progress log with it. The aborted goal is never re-archived later
	// either: archiveStaleGoalOnTurnStart only sweeps goals whose status
	// is still "active" (turn_state_finalize.go), so an aborted goal
	// would sit in the active dir forever.
	//
	// An Archive failure does NOT undo the Write: the abort metadata is
	// already on disk at the active path. We report "failed" because the
	// goal file is NOT in the archive dir, so we must not tell the user
	// it was archived.
	//
	// ErrNotFound is the ONE exception: Store.Archive returns it when the
	// source file has already been moved (Store.Archive's own doc says it
	// is "idempotent at the file-system level" — a parallel archive call
	// from another turn-exit hook moved it first). Two hooks can fire in
	// the same turn (Hook 2 runTurn panic + Hook 3 BoundedRetry
	// OnExhausted), and both can pass the StatusActive guard before either
	// writes. In that race the goal IS in the archive dir — reporting
	// "failed" would be a lie, and returning an error would make the
	// caller log a spurious warning.
	if err := store.Archive(sessionKey); err != nil {
		if errors.Is(err, goal.ErrNotFound) {
			// Already archived by a concurrent hook — the goal is in the
			// archive dir, which is exactly what we wanted.
			logger.InfoCF("agent", "finalizeGoalOnTurnEnd: already archived by a concurrent hook",
				map[string]any{
					"session": sessionKey,
					"name":    g.Name,
					"reason":  reason,
				})
			ts.recordGoalArchiveOutcome(GoalArchiveOutcomeArchived)
			return GoalArchiveOutcomeArchived, nil
		}
		logger.WarnCF("agent", "finalizeGoalOnTurnEnd: archive failed",
			map[string]any{
				"session": sessionKey,
				"name":    g.Name,
				"reason":  reason,
				"error":   err.Error(),
			})
		ts.recordGoalArchiveOutcome(GoalArchiveOutcomeFailed)
		return GoalArchiveOutcomeFailed, err
	}

	logger.InfoCF("agent", "Goal aborted by finalizeGoalOnTurnEnd",
		map[string]any{
			"agent_id":   ts.agent.ID,
			"session":    sessionKey,
			"name":       g.Name,
			"reason":     reason,
			"aborted_at": now.Format(time.RFC3339),
			"archived":   true,
		})
	ts.recordGoalArchiveOutcome(GoalArchiveOutcomeArchived)
	return GoalArchiveOutcomeArchived, nil
}

// recordGoalArchiveOutcome stores the archive outcome on the turn state.
//
// "First terminal truth wins": a successful archive (Archived) is the
// strongest fact and always overwrites; a weaker outcome (None / Unknown /
// Failed) never overwrites an Archived that already happened.
func (ts *turnState) recordGoalArchiveOutcome(outcome GoalArchiveOutcome) {
	if ts == nil {
		return
	}
	if ts.goalArchiveOutcome == GoalArchiveOutcomeArchived && outcome != GoalArchiveOutcomeArchived {
		return
	}
	ts.goalArchiveOutcome = outcome
}

// goalArchiveRequestedFromState inspects whether the current turn has
// requested goal archive via Phase 5 trigger flags. Used by callers
// (Hook 2/3/4) to decide whether to invoke Hook 1 (finalizeGoalOnTurnEnd)
// after the runTurn returns.
//
// Returns the GoalAbortReason* string (or "" if no archive was requested).
// Callers should also short-circuit on empty reason so this is safe to
// call unconditionally.
func (ts *turnState) goalArchiveRequestedFromState() string {
	if ts == nil {
		return ""
	}
	if !ts.goalArchiveRequested {
		return ""
	}
	// Phase 5 sets goalArchiveRequested but does not distinguish the
	// specific reason — pick a default that matches the most common
	// trigger (tool-exec error retry exhaustion).
	return GoalAbortReasonBexhausted + ":recovery_trigger"
}

// archiveStaleGoalOnTurnStart is the Phase 11 stale-recovery hook fired at
// the START of every turn (before SetUpTurn reads the goal store). It
// sweeps any StatusActive goal left on disk from a prior turn — the
// per-turn scope means a goal that did not transition to
// StatusCompleted/StatusArchived/StatusAborted before the previous turn
// ended is by definition stale and must not confuse the LLM on the new
// turn.
//
// Behavior:
//   - No workspace / no session key / no store → return nil (no-op).
//   - No active goal on disk → return nil (idempotent).
//   - Active goal on disk → mark StatusAborted + AbortReason="stale_turn_boundary"
//   - AbortedAt=now, write back, then move to archive/ dir.
//   - All errors are propagated (caller logs but does not fail SetupTurn
//     because the worst case is a stale file that the LLM will
//     surface via view_goal — recoverable on the next iteration).
//
// Wired from pkg/agent/pipeline_setup.go::SetupTurn as the very first
// step before any other state read.
func archiveStaleGoalOnTurnStart(al *AgentLoop, sessionKey string) error {
	if al == nil {
		log.Printf("DEBUG[12.16] archiveStaleGoalOnTurnStart SKIP al=nil")
		return nil
	}
	// Test-only escape hatch: tests that pre-seed an active goal file
	// before runAgentLoop need the goal to survive into GoalPhaseOpen
	// (otherwise the execution gate added in Phase 12.3 blocks all
	// non-[set_goal] tools at iter 1). Production callers MUST leave
	// skipGoalArchiveOnTurnStart=false.
	if al.skipGoalArchiveOnTurnStart.Load() {
		log.Printf(
			"DEBUG[12.16] archiveStaleGoalOnTurnStart SKIP skipGoalArchiveOnTurnStart=true session=%s",
			sessionKey,
		)
		return nil
	}
	if al.goalStore() == nil {
		log.Printf("DEBUG[12.16] archiveStaleGoalOnTurnStart SKIP goalStore=nil session=%s", sessionKey)
		return nil
	}
	if sessionKey == "" {
		log.Printf("DEBUG[12.16] archiveStaleGoalOnTurnStart SKIP sessionKey=empty")
		return nil
	}
	store := al.goalStore()
	g, err := store.Read(sessionKey)
	if err != nil {
		log.Printf("DEBUG[12.16] archiveStaleGoalOnTurnStart Read err session=%s err=%v", sessionKey, err)
		// Missing/unreadable file → not stale.
		return nil
	}
	if g == nil || g.Status != goal.StatusActive {
		if g == nil {
			log.Printf("DEBUG[12.16] archiveStaleGoalOnTurnStart no-op session=%s goal=nil", sessionKey)
		} else {
			log.Printf(
				"DEBUG[12.16] archiveStaleGoalOnTurnStart no-op session=%s status=%s (not active)",
				sessionKey,
				g.Status,
			)
		}
		return nil
	}
	log.Printf(
		"DEBUG[12.16] archiveStaleGoalOnTurnStart ARCHIVING session=%s name=%s status=%s",
		sessionKey,
		g.Name,
		g.Status,
	)
	now := time.Now().UTC()
	g.Status = goal.StatusAborted
	g.AbortedAt = &now
	g.AbortReason = "stale_turn_boundary"
	g.UpdatedAt = now
	if err := store.Write(sessionKey, g); err != nil {
		log.Printf("DEBUG[12.16] archiveStaleGoalOnTurnStart Write FAILED session=%s err=%v", sessionKey, err)
		return err
	}
	logger.InfoCF("agent", "Stale active goal archived on turn start",
		map[string]any{
			"session": sessionKey,
			"name":    g.Name,
		})
	if err := store.Archive(sessionKey); err != nil {
		log.Printf("DEBUG[12.16] archiveStaleGoalOnTurnStart Archive FAILED session=%s err=%v", sessionKey, err)
		return err
	}
	log.Printf("DEBUG[12.16] archiveStaleGoalOnTurnStart Archive OK session=%s name=%s", sessionKey, g.Name)
	return nil
}

// archiveAndResetPriorTurnGoal is the Phase 12.25 cross-turn scope hook.
// It is fired at the START of every new turn (after SetupTurn, BEFORE the
// Phase 12.9 cap+1 pre-loop bump) to enforce the per-turn goal scope:
//
//  1. Archive any unarchived prior-turn active goal on disk (delegates to
//     archiveStaleGoalOnTurnStart for the durable side-effect — file move
//     to archive/ dir).
//  2. Reset in-memory turn-state goal flags so the new turn starts with a
//     clean slate (regardless of whether the prior turn finished or was
//     interrupted). Reset fields:
//     - ts.goalFinalized = false
//     - ts.postCompleteGoalReportSent = false
//     - ts.goalArchiveRequested = false
//     - ts.pendingFinalReportIter = false
//
// Order rationale (Q6 in plan §14): archive FIRST (durable side-effect)
// then reset (in-memory). If the reset were first, an interrupted archive
// would leave in-memory state inconsistent with disk state. By archiving
// first, disk state is always committed before in-memory state is wiped.
//
// Errors from the archive sub-step are propagated (caller logs but does
// not fail the turn — same best-effort policy as archiveStaleGoalOnTurnStart).
//
// Wired from pkg/agent/turn_coord.go::runTurn AFTER SetupTurn and BEFORE
// the Phase 12.9 pre-loop cap+1 bump. This replaces the Phase 12.9
// cross-turn final-report-iter mechanism with explicit per-turn scope.
func archiveAndResetPriorTurnGoal(al *AgentLoop, ts *turnState) error {
	// Step 1: archive prior turn's unarchived active goal (durable).
	if err := archiveStaleGoalOnTurnStart(al, ts.sessionKey); err != nil {
		logger.WarnCF("agent", "phase12.25 archive-and-reset: archive failed",
			map[string]any{
				"session_key": ts.sessionKey,
				"error":       err.Error(),
			})
		// Continue with reset anyway — in-memory state must still be
		// wiped for the new turn to start clean.
	}
	// Step 2: reset in-memory goal flags (per-turn scope).
	ts.goalFinalized = false
	ts.postCompleteGoalReportSent = false
	ts.goalArchiveRequested = false
	ts.pendingFinalReportIter = false
	logger.InfoCF("agent", "phase12.25 archive-and-reset: in-memory state cleared",
		map[string]any{
			"session_key": ts.sessionKey,
			"turn_id":     ts.turnID,
		})
	return nil
}
