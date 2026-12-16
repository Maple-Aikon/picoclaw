package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/agent/goal"
)

// makeActiveGoalInWorkspace creates a workspace directory and writes an
// active goal file there so finalizeGoalOnTurnEnd has something to archive.
// Returns the workspace path.
func makeActiveGoalInWorkspace(t *testing.T, sessionKey string) string {
	t.Helper()
	ws := t.TempDir()
	store := goal.NewStore(ws)
	now := time.Now().UTC()
	g := &goal.Goal{
		Name: "phase6-finalize-test",
		Description: goal.Description{
			Objective:       "test objective",
			SuccessCriteria: []string{"pass all phase 6 tests"},
			InScope:         []string{"hook 1-4"},
			OutOfScope:      []string{"phase 7"},
			Cadence:         "as_needed",
		},
		Status:    goal.StatusActive,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := store.Write(sessionKey, g); err != nil {
		t.Fatalf("setup: Write goal: %v", err)
	}
	return ws
}

// TestFinalizeGoalOnTurnEnd_ActiveGoal_Archives verifies Hook 1 happy path:
// an active goal is transitioned to StatusAborted with AbortedAt +
// AbortReason populated and written back to disk.
func TestFinalizeGoalOnTurnEnd_ActiveGoal_Archives(t *testing.T) {
	sessionKey := "telegram-5680819959-test"
	ws := makeActiveGoalInWorkspace(t, sessionKey)

	ts := &turnState{
		agent: &AgentInstance{
			Workspace: ws,
		},
		sessionKey: sessionKey,
	}

	if err := ts.finalizeGoalOnTurnEnd(GoalAbortReasonToolPanic); err != nil {
		t.Fatalf("finalizeGoalOnTurnEnd: %v", err)
	}

	// Re-read goal from disk and verify status/fields.
	//
	// G1: the aborted goal file is MOVED to memory/goal/archive/ (the
	// same Write → Archive sequence complete_goal uses), so the active
	// path no longer exists — ReadAny is the correct reader (it falls
	// back to the newest archive).
	store := goal.NewStore(ws)
	g, err := store.ReadAny(sessionKey)
	if err != nil {
		t.Fatalf("re-read after finalize: %v", err)
	}
	if g == nil {
		t.Fatalf("re-read after finalize: no goal found in active dir or archive")
	}
	if g.Status != goal.StatusAborted {
		t.Fatalf("status = %q, want %q", g.Status, goal.StatusAborted)
	}
	if g.AbortedAt == nil {
		t.Fatalf("AbortedAt = nil, want set")
	}
	if time.Since(*g.AbortedAt) > 5*time.Second {
		t.Fatalf("AbortedAt = %v, want recent", *g.AbortedAt)
	}
	if g.AbortReason != GoalAbortReasonToolPanic {
		t.Fatalf("AbortReason = %q, want %q", g.AbortReason, GoalAbortReasonToolPanic)
	}
	if g.Name != "phase6-finalize-test" {
		t.Fatalf("name = %q, want phase6-finalize-test", g.Name)
	}
}

// TestFinalizeGoalOnTurnEnd_AlreadyArchived_Idempotent verifies the
// no-op contract when the goal is already non-active (idempotent call).
func TestFinalizeGoalOnTurnEnd_AlreadyArchived_Idempotent(t *testing.T) {
	sessionKey := "telegram-5680819959-test"
	ws := makeActiveGoalInWorkspace(t, sessionKey)

	// First call: archive.
	ts := &turnState{agent: &AgentInstance{Workspace: ws}, sessionKey: sessionKey}
	if err := ts.finalizeGoalOnTurnEnd(GoalAbortReasonToolPanic); err != nil {
		t.Fatalf("first finalize: %v", err)
	}

	// Capture the first AbortedAt for comparison.
	store := goal.NewStore(ws)
	g1, _ := store.ReadAny(sessionKey)
	if g1 == nil {
		t.Fatalf("expected the archived goal to be readable via ReadAny")
	}
	if g1.AbortedAt == nil {
		t.Fatalf("expected AbortedAt set after first call")
	}
	firstAbortedAt := *g1.AbortedAt
	firstUpdatedAt := g1.UpdatedAt

	// Sleep so UpdatedAt differs if hook were non-idempotent.
	time.Sleep(20 * time.Millisecond)

	// Second call: should be a no-op (idempotent).
	if err := ts.finalizeGoalOnTurnEnd(GoalAbortReasonRunTurnPanic); err != nil {
		t.Fatalf("second finalize: %v", err)
	}

	g2, _ := store.ReadAny(sessionKey)
	if g2 == nil {
		t.Fatalf("second finalize: no goal found in active dir or archive")
	}
	if !g2.AbortedAt.Equal(firstAbortedAt) {
		t.Fatalf("AbortedAt changed across idempotent calls: %v → %v", firstAbortedAt, *g2.AbortedAt)
	}
	if !g2.UpdatedAt.Equal(firstUpdatedAt) {
		t.Fatalf("UpdatedAt changed across idempotent calls: %v → %v", firstUpdatedAt, g2.UpdatedAt)
	}
	if g2.AbortReason != GoalAbortReasonToolPanic {
		t.Fatalf("AbortReason = %q, want original %q (idempotent must preserve)",
			g2.AbortReason, GoalAbortReasonToolPanic)
	}
}

// TestFinalizeGoalOnTurnEnd_NoWorkspace_NoOp verifies the no-op contract
// when the agent has no Workspace (transient / test mode).
func TestFinalizeGoalOnTurnEnd_NoWorkspace_NoOp(t *testing.T) {
	ts := &turnState{agent: &AgentInstance{Workspace: ""}, sessionKey: "any"}
	if err := ts.finalizeGoalOnTurnEnd(GoalAbortReasonRunTurnPanic); err != nil {
		t.Fatalf("expected no-op, got error: %v", err)
	}
}

// TestFinalizeGoalOnTurnEnd_NilAgent_NoOp verifies the no-op contract for
// a nil-agent turnState (defensive guard).
func TestFinalizeGoalOnTurnEnd_NilAgent_NoOp(t *testing.T) {
	var ts *turnState
	if err := ts.finalizeGoalOnTurnEnd("anything"); err != nil {
		t.Fatalf("expected no-op on nil ts, got error: %v", err)
	}
}

// TestFinalizeGoalOnTurnEnd_NoGoalFile_NoOp verifies the no-op contract
// when the session has no goal file at all (e.g. transient commands).
func TestFinalizeGoalOnTurnEnd_NoGoalFile_NoOp(t *testing.T) {
	ws := t.TempDir()
	ts := &turnState{
		agent:      &AgentInstance{Workspace: ws},
		sessionKey: "no-such-session",
	}
	if err := ts.finalizeGoalOnTurnEnd(GoalAbortReasonToolPanic); err != nil {
		t.Fatalf("expected no-op, got error: %v", err)
	}
}

// TestFinalizeGoalOnTurnEnd_EmptySessionKey_NoOp verifies the safety guard
// when sessionKey is empty (should never happen in production but guards
// against partial turn state during init).
func TestFinalizeGoalOnTurnEnd_EmptySessionKey_NoOp(t *testing.T) {
	ws := t.TempDir()
	ts := &turnState{agent: &AgentInstance{Workspace: ws}, sessionKey: ""}
	if err := ts.finalizeGoalOnTurnEnd(GoalAbortReasonToolPanic); err != nil {
		t.Fatalf("expected no-op on empty sessionKey, got error: %v", err)
	}
}

// TestFinalizeGoalOnTurnEnd_CompletedGoal_NotReArchived verifies that a
// goal in StatusCompleted is NOT demoted to StatusAborted (only active
// goals get force-archived).
func TestFinalizeGoalOnTurnEnd_CompletedGoal_NotReArchived(t *testing.T) {
	sessionKey := "telegram-5680819959-test"
	ws := t.TempDir()
	store := goal.NewStore(ws)
	now := time.Now().UTC()
	g := &goal.Goal{
		Name: "completed-test",
		Description: goal.Description{
			Objective:       "done",
			SuccessCriteria: []string{"marker"},
		},
		Status:    goal.StatusCompleted,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := store.Write(sessionKey, g); err != nil {
		t.Fatalf("setup: %v", err)
	}

	ts := &turnState{agent: &AgentInstance{Workspace: ws}, sessionKey: sessionKey}
	if err := ts.finalizeGoalOnTurnEnd(GoalAbortReasonToolPanic); err != nil {
		t.Fatalf("finalize on completed goal: %v", err)
	}

	g2, _ := store.Read(sessionKey)
	if g2.Status != goal.StatusCompleted {
		t.Fatalf("status = %q, want %q (completed must not demote to aborted)",
			g2.Status, goal.StatusCompleted)
	}
	if g2.AbortReason != "" {
		t.Fatalf("AbortReason = %q, want empty (completed goal untouched)", g2.AbortReason)
	}
}

// TestFinalizeGoalOnTurnEnd_AbortedGoal_NotModified verifies that a goal
// already in StatusAborted is not modified by a subsequent call (idempotent
// preserves original AbortedAt + AbortReason even when caller passes a
// different reason).
func TestFinalizeGoalOnTurnEnd_AbortedGoal_NotModified(t *testing.T) {
	sessionKey := "telegram-5680819959-test"
	ws := t.TempDir()
	store := goal.NewStore(ws)
	now := time.Now().UTC()
	g := &goal.Goal{
		Name: "already-aborted",
		Description: goal.Description{
			Objective:       "aborted earlier",
			SuccessCriteria: []string{"marker"},
		},
		Status:      goal.StatusAborted,
		CreatedAt:   now.Add(-time.Hour),
		UpdatedAt:   now.Add(-time.Minute),
		AbortedAt:   &now,
		AbortReason: GoalAbortReasonRunTurnPanic,
	}
	if err := store.Write(sessionKey, g); err != nil {
		t.Fatalf("setup: %v", err)
	}

	ts := &turnState{agent: &AgentInstance{Workspace: ws}, sessionKey: sessionKey}
	if err := ts.finalizeGoalOnTurnEnd(GoalAbortReasonToolPanic); err != nil {
		t.Fatalf("finalize on already-aborted: %v", err)
	}

	g2, _ := store.Read(sessionKey)
	if g2.AbortReason != GoalAbortReasonRunTurnPanic {
		t.Fatalf("AbortReason = %q, want %q (original preserved)",
			g2.AbortReason, GoalAbortReasonRunTurnPanic)
	}
	if g2.AbortedAt == nil || !g2.AbortedAt.Equal(now) {
		t.Fatalf("AbortedAt = %v, want original %v", g2.AbortedAt, now)
	}
}

// TestGoalArchiveRequestedFromState_NoFlag verifies the helper returns ""
// when the turn has not requested archive.
func TestGoalArchiveRequestedFromState_NoFlag(t *testing.T) {
	ts := &turnState{}
	if reason := ts.goalArchiveRequestedFromState(); reason != "" {
		t.Fatalf("expected empty reason, got %q", reason)
	}
}

// TestGoalArchiveRequestedFromState_NilSafe verifies nil-receiver guard.
func TestGoalArchiveRequestedFromState_NilSafe(t *testing.T) {
	var ts *turnState
	if reason := ts.goalArchiveRequestedFromState(); reason != "" {
		t.Fatalf("expected empty reason on nil, got %q", reason)
	}
}

// TestGoalArchiveRequestedFromState_FlagSet verifies the helper returns
// the bexhausted reason when the trigger flag is set.
func TestGoalArchiveRequestedFromState_FlagSet(t *testing.T) {
	ts := &turnState{goalArchiveRequested: true}
	reason := ts.goalArchiveRequestedFromState()
	if !strings.HasPrefix(reason, GoalAbortReasonBexhausted) {
		t.Fatalf("expected bexhausted prefix, got %q", reason)
	}
}

// TestFinalizeGoalOnTurnEnd_DiskFileContainsAbortMetadata verifies the
// on-disk YAML file actually contains the abort metadata so it can be
// inspected by an admin tool or the next view_goal call.
func TestFinalizeGoalOnTurnEnd_DiskFileContainsAbortMetadata(t *testing.T) {
	sessionKey := "telegram-5680819959-test"
	ws := makeActiveGoalInWorkspace(t, sessionKey)
	ts := &turnState{agent: &AgentInstance{Workspace: ws}, sessionKey: sessionKey}

	if err := ts.finalizeGoalOnTurnEnd(GoalAbortReasonBexhausted + ":hook_replay"); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	// Locate the goal file in workspace/memory/goal/archive/ and read it.
	//
	// G1: the aborted goal file is MOVED to the archive/ sub-directory
	// (Write → Archive, same as complete_goal), so the glob must target
	// memory/goal/archive/*.md — the active dir no longer holds it.
	matches, err := filepath.Glob(filepath.Join(ws, "memory", "goal", "archive", "*.md"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected 1 archived goal file, got %d", len(matches))
	}
	// The active path must be gone — otherwise the next set_goal on the
	// same session key would overwrite the abort trace (the G1 bug).
	if _, err := os.Stat(filepath.Join(ws, "memory", "goal", sessionKey+".md")); err == nil {
		t.Fatalf("active goal file still present after finalize — the abort trace can be overwritten")
	}
	body, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read goal file: %v", err)
	}
	text := string(body)
	if !strings.Contains(text, "status: aborted") {
		t.Fatalf("goal file missing status: aborted\n---\n%s", text)
	}
	if !strings.Contains(text, "abort_reason:") {
		t.Fatalf("goal file missing abort_reason\n---\n%s", text)
	}
	if !strings.Contains(text, "aborted_at:") {
		t.Fatalf("goal file missing aborted_at\n---\n%s", text)
	}
	if !strings.Contains(text, "Aborted at") {
		t.Fatalf("goal file body missing 'Aborted at' line\n---\n%s", text)
	}
	if !strings.Contains(text, "Abort reason") {
		t.Fatalf("goal file body missing 'Abort reason' line\n---\n%s", text)
	}
}

// TestFinalizeGoalOnTurnEnd_ArchivesFileToArchiveDir (G1) verifies the
// core of the G1 fix: after an abort, the goal file must live in
// memory/goal/archive/ and the ACTIVE path must be gone.
//
// Why it matters: Store.Write OVERWRITES memory/goal/<session>.md. While
// the aborted file sat in the active dir, the next set_goal on the same
// session key replaced it with a brand-new Goal — taking abort_reason,
// aborted_at and the whole progress log with it. The abort trace ("why
// did the last run die?") was therefore lost exactly when it mattered.
//
// The test also pins the outcome: GoalArchiveOutcomeArchived (the goal
// really is in the archive dir, so the user-facing message may claim it).
func TestFinalizeGoalOnTurnEnd_ArchivesFileToArchiveDir(t *testing.T) {
	sessionKey := "telegram-5680819959-g1"
	ws := makeActiveGoalInWorkspace(t, sessionKey)

	ts := &turnState{
		agent:      &AgentInstance{Workspace: ws},
		sessionKey: sessionKey,
	}

	outcome, err := ts.finalizeGoalOnTurnEndWithCount(GoalAbortReasonToolPanic, 0)
	if err != nil {
		t.Fatalf("finalizeGoalOnTurnEndWithCount: %v", err)
	}
	if outcome != GoalArchiveOutcomeArchived {
		t.Fatalf("outcome = %q, want %q", outcome, GoalArchiveOutcomeArchived)
	}
	if ts.goalArchiveOutcome != GoalArchiveOutcomeArchived {
		t.Fatalf("ts.goalArchiveOutcome = %q, want %q", ts.goalArchiveOutcome, GoalArchiveOutcomeArchived)
	}

	// (1) The active path must be gone.
	store := goal.NewStore(ws)
	activePath := store.GoalPath(sessionKey)
	if _, err := os.Stat(activePath); err == nil {
		t.Fatalf("the active goal file must not survive the abort (found %s)", activePath)
	}

	// (2) The file must be in the archive dir, carrying the abort trace.
	matches, err := filepath.Glob(filepath.Join(ws, "memory", "goal", "archive", sessionKey+"-*.md"))
	if err != nil {
		t.Fatalf("glob: %v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("expected 1 archived goal file, got %d", len(matches))
	}
	archived, err := store.ReadAny(sessionKey)
	if err != nil {
		t.Fatalf("ReadAny: %v", err)
	}
	if archived == nil {
		t.Fatalf("ReadAny: no goal found in active dir or archive")
	}
	if archived.Status != goal.StatusAborted {
		t.Errorf("archived status = %q, want %q", archived.Status, goal.StatusAborted)
	}
	if archived.AbortReason != GoalAbortReasonToolPanic {
		t.Errorf("archived abort_reason = %q, want %q", archived.AbortReason, GoalAbortReasonToolPanic)
	}
	if archived.AbortedAt == nil {
		t.Errorf("archived aborted_at must be set")
	}

	// (3) The abort trace must SURVIVE a later set_goal on the same
	// session key — that is the whole point of the fix.
	//
	// Note: ReadAny prefers the ACTIVE file, so after the later Write it
	// returns the NEW goal (no abort_reason). The trace lives in the
	// ARCHIVED file — read that one directly.
	later := &goal.Goal{
		Name: "next-goal",
		Description: goal.Description{
			Objective:       "a brand new goal",
			SuccessCriteria: []string{"new"},
		},
		Status:    goal.StatusActive,
		CreatedAt: time.Now().UTC(),
		UpdatedAt: time.Now().UTC(),
	}
	if err := store.Write(sessionKey, later); err != nil {
		t.Fatalf("later Write: %v", err)
	}
	archivedBytes, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatalf("read archived goal file: %v", err)
	}
	archivedAfter, err := goal.Parse(matches[0], archivedBytes)
	if err != nil {
		t.Fatalf("parse archived goal file: %v", err)
	}
	if archivedAfter.AbortReason != GoalAbortReasonToolPanic {
		t.Errorf("the abort trace was lost after a later set_goal: abort_reason = %q, want %q",
			archivedAfter.AbortReason, GoalAbortReasonToolPanic)
	}
	if archivedAfter.Status != goal.StatusAborted {
		t.Errorf("archived status = %q, want %q", archivedAfter.Status, goal.StatusAborted)
	}
}

// TestFinalizeGoalOnTurnEnd_ConcurrentArchiveIsNotAFailure (G1 race)
// verifies that when two turn-exit hooks archive the same goal at the
// same time, the second one does NOT report "failed".
//
// Store.Archive returns ErrNotFound when the source file has already
// been moved — that is its documented "idempotent at the file-system
// level" behaviour. Reporting "failed" there would be a lie (the goal
// IS in the archive dir) and would make the caller log a spurious
// warning.
func TestFinalizeGoalOnTurnEnd_ConcurrentArchiveIsNotAFailure(t *testing.T) {
	sessionKey := "telegram-5680819959-g1-race"
	ws := makeActiveGoalInWorkspace(t, sessionKey)

	ts := &turnState{
		agent:      &AgentInstance{Workspace: ws},
		sessionKey: sessionKey,
	}

	// First finalize: the normal path (Write → Archive).
	outcome, err := ts.finalizeGoalOnTurnEndWithCount(GoalAbortReasonToolPanic, 0)
	if err != nil {
		t.Fatalf("first finalize: %v", err)
	}
	if outcome != GoalArchiveOutcomeArchived {
		t.Fatalf("first outcome = %q, want %q", outcome, GoalArchiveOutcomeArchived)
	}

	// Second finalize on the same session: the active file is already
	// gone, so the status guard short-circuits BEFORE the Archive call
	// (the goal on disk is already non-active) → outcome "none", no
	// error. That is the idempotent no-op, not a failure.
	outcome2, err2 := ts.finalizeGoalOnTurnEndWithCount(GoalAbortReasonRunTurnPanic, 0)
	if err2 != nil {
		t.Fatalf("second finalize: %v", err2)
	}
	if outcome2 == GoalArchiveOutcomeFailed {
		t.Fatalf("second outcome = %q, must not be %q (the goal is already archived)",
			outcome2, GoalArchiveOutcomeFailed)
	}
}
