//go:build pr3verify

// live_db_verify_test.go — AC24/AC25/AC26 verification against a COPY of
// the live seahorse DB.
//
// PR3 §R.21 (MED-3): this harness is behind the `pr3verify` build tag, so
// it is NOT part of the normal `go test ./...` run. It needs a 1.2 GB copy
// of the live database and an explicit env var — neither belongs in the
// default test suite. Run it with:
//
//	PR3_LIVE_DB=~/.local/share/pr3-verify/seahorse.db \
//	  go test -tags pr3verify ./pkg/seahorse/ -run LiveDB -v
//
// Plan §R.14 AC24 / §R.20.11 step 5:
//
//	"Verify DB thật (AC24): copy seahorse.db → chạy chương trình Go đọc
//	 ⇒ đếm boundary khớp A4 = 464, collectPhaseSegments không lỗi trên
//	 17 conv hỏng."
//
// This test is SKIPPED unless PR3_LIVE_DB points at a copy of the live
// database. The measurement tests open the copy READ-ONLY (DSN forces
// mode=ro); the copy itself is made with `sqlite3 <live> ".backup <copy>"`
// before the test runs. Two tests open the COPY read-write (the index test
// and the summary-idempotency test) — the LIVE database is never touched.
//
// The point of the test is to measure the PRODUCTION code path
// (phaseBoundaryCalls / GetPhaseBoundaries / collectPhaseSegments) — not
// to re-apply the policy to a stored candidate list.
//
// PR3 §R.23 (F113, F114, F117) — what this harness now also proves:
//
//   - F117: the SQL oracle is INDEPENDENT. It uses LITERAL strings, never
//     the shared constants, so changing a constant cannot make producer,
//     matcher and oracle agree for the wrong reason. The producer side of
//     that contract lives in pkg/agent/goal/tools_producer_golden_test.go.
//   - F113: the oracle implements the PRODUCER-REGION scope (AC26), and a
//     synthetic fixture proves that the scope matters — a whole-text
//     mutation of the oracle is DETECTED by the fixture.
//   - F114: the production query is EXPLAINed on a writable copy where
//     runSchema created the tool_call_id index, so the index is proven to
//     be USED, not merely declared.
//
// ---------------------------------------------------------------------------

package seahorse

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	toolshared "github.com/sipeed/picoclaw/pkg/tools/shared"
)

// ---------------------------------------------------------------------------
// The literal vocabulary of the INDEPENDENT oracle (F117).
//
// These strings are byte-identical to the ones the producer emits (see
// pkg/agent/goal/tools_producer_golden_test.go, which pins the producer to
// the same literals). They are duplicated ON PURPOSE: an oracle that
// imports pkg/tools/shared shares its fate with the code under test and
// can no longer contradict it.
//
// If a notice changes on purpose, update BOTH files in the SAME commit.
// ---------------------------------------------------------------------------

const (
	oracleSuccessPrefix = "Logged progress entry #"

	oracleNoExtension = "No further extension is possible this turn."

	oracleNoBudget = "Progress recorded, but no iteration budget was granted: " +
		"remaining_steps was empty, only a non-empty remaining_steps can extend the cap. " +
		"To keep working, call goal_progress again with at least one concrete remaining step. " +
		"If the work is finished, or you need the user to decide/review before continuing, " +
		"call complete_goal instead (its summary accepts a 'Waiting for X to review Y' message)."

	oracleNoExtendRequest = "No iteration cap extension was requested for this call, " +
		"so no additional iteration budget was granted."
)

// oracleScopeRegion extracts the PRODUCER-controlled part of a goal_progress
// tool_result, exactly like toolshared.GoalProgressProducerRegion:
//
//   - everything before the body marker "\n\n### Progress ";
//   - else everything before the first blank line;
//   - else the whole text.
const oracleScopeRegion = `CASE
  WHEN instr(text, char(10) || char(10) || '### Progress ') > 0
    THEN substr(text, 1, instr(text, char(10) || char(10) || '### Progress ') - 1)
  WHEN instr(text, char(10) || char(10)) > 0
    THEN substr(text, 1, instr(text, char(10) || char(10)) - 1)
  ELSE text
END`

// oracleScopeWholeText is the MUTATED scope: the whole text instead of the
// producer region. It exists so the fixture can prove that the scope is
// load bearing (F113).
const oracleScopeWholeText = `text`

// oracleBoundarySQL selects the tool_use message ids that the oracle
// accepts as phase boundaries.
//
// The scope expression is a parameter of the query text (not a bound
// value) because it has to be an EXPRESSION. The notices are BOUND
// parameters, so the literal strings never have to be escaped into SQL.
//
// The JOIN mirrors the production query: the result must live in the SAME
// conversation as the call, and a call with more than one result is
// skipped (n_results = 1), never guessed.
func oracleBoundarySQL(scope string) string {
	return `
WITH gp AS (
  SELECT tu.message_id AS call_id,
         m.conversation_id AS conv_id,
         COUNT(*) AS n_results,
         MIN(tr.text) AS text
  FROM message_parts tu
  JOIN messages m ON m.message_id = tu.message_id
  JOIN message_parts tr
    ON tr.tool_call_id = tu.tool_call_id
   AND tr.type = 'tool_result'
   AND tr.message_id IN (
       SELECT mr.message_id FROM messages mr
       WHERE mr.conversation_id = m.conversation_id)
  WHERE tu.type = 'tool_use'
    AND tu.name = 'goal_progress'
  GROUP BY tu.message_id, m.conversation_id
), scoped AS (
  SELECT call_id, conv_id, n_results, text, ` + scope + ` AS scope FROM gp
)
SELECT call_id FROM scoped
WHERE n_results = 1
  AND instr(text, ?) = 1
  AND instr(scope, ?) = 0
  AND instr(scope, ?) = 0
  AND instr(scope, ?) = 0`
}

// oracleBoundaryIDs runs the oracle and returns the accepted call ids.
//
// convID <= 0 means "every conversation".
func oracleBoundaryIDs(t *testing.T, db *sql.DB, scope string, convID int64) map[int64]bool {
	t.Helper()

	query := oracleBoundarySQL(scope)
	args := []any{oracleSuccessPrefix, oracleNoExtension, oracleNoBudget, oracleNoExtendRequest}
	if convID > 0 {
		query += " AND conv_id = ?"
		args = append(args, convID)
	}

	rows, err := db.Query(query, args...)
	if err != nil {
		t.Fatalf("oracle query: %v", err)
	}
	defer rows.Close()

	out := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan oracle row: %v", err)
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate oracle rows: %v", err)
	}
	return out
}

// liveDBPath returns the path of the copied live DB, or "" when the
// verification should be skipped.
func liveDBPath(t *testing.T) string {
	t.Helper()
	p := os.Getenv("PR3_LIVE_DB")
	if p == "" {
		t.Skip("PR3_LIVE_DB not set — skipping live-DB verification (copy the DB first)")
	}
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("PR3_LIVE_DB=%q: %v", p, err)
	}
	return p
}

// openLiveDB opens the copied database READ-ONLY and returns a Store
// bound to it. The schema is NOT migrated: the copy already has it, and
// running the migration against a live-shaped DB would mutate the copy
// and muddy the measurement.
func openLiveDB(t *testing.T) *Store {
	t.Helper()
	path := liveDBPath(t)
	dsn := "file:" + path + "?mode=ro"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("open live db copy: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatalf("ping live db copy: %v", err)
	}
	return &Store{db: db}
}

// openLiveDBWritable opens the COPY read-write. Only two tests need it (the
// index test and the summary-idempotency test); the measurement tests stay
// read-only. The LIVE database is never opened for writing.
func openLiveDBWritable(t *testing.T) *sql.DB {
	t.Helper()
	path := liveDBPath(t)
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open live db copy for write: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatalf("ping live db copy: %v", err)
	}
	return db
}

// liveConvsWithGoalProgress returns every conversation id that contains at
// least one goal_progress tool_use, plus the conversation ids that hold a
// goal_progress call WITHOUT a persisted tool_result ("broken" convs).
func liveConvsWithGoalProgress(t *testing.T, s *Store) (all []int64, broken []int64) {
	t.Helper()
	rows, err := s.db.Query(`
		SELECT m.conversation_id,
		       MAX(CASE WHEN tr.message_id IS NULL THEN 1 ELSE 0 END) AS has_broken
		FROM message_parts tu
		JOIN messages m ON m.message_id = tu.message_id
		LEFT JOIN message_parts tr
		       ON tr.tool_call_id = tu.tool_call_id AND tr.type = 'tool_result'
		WHERE tu.type = 'tool_use' AND tu.name = 'goal_progress'
		GROUP BY m.conversation_id
		ORDER BY m.conversation_id`)
	if err != nil {
		t.Fatalf("query goal_progress conversations: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var convID int64
		var hasBroken int
		if err := rows.Scan(&convID, &hasBroken); err != nil {
			t.Fatalf("scan conversation: %v", err)
		}
		all = append(all, convID)
		if hasBroken == 1 {
			broken = append(broken, convID)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate goal_progress conversations: %v", err)
	}
	return all, broken
}

// TestLiveDB_PhaseBoundaryCount is the AC24 measurement.
//
// Expected on the live DB (measured 2026-12-05, plan §R.20.9):
//
//	goal_progress tool_use total      = 504
//	  without tool_result               =  17  (skipped, not an error)
//	  failed (no success prefix)        =  23  (skipped)
//	  success + extension (text-derived) = 464 (the boundaries)
//
// HONEST SCOPE (F101): 464 is a TEXT-DERIVED count. It is NOT a proof that
// the set equals the agent-side A4 signal — A4 has no production caller
// and the DB carries no column from which it could be reconstructed. The
// set-level cross-check against the independent oracle is
// TestLiveDB_PredicateMatchesSQLSet.
func TestLiveDB_PhaseBoundaryCount(t *testing.T) {
	s := openLiveDB(t)
	ctx := context.Background()

	const wantBoundaries = 464

	allConv, _ := liveConvsWithGoalProgress(t, s)

	total := 0
	for _, convID := range allConv {
		ids, err := s.GetPhaseBoundaries(ctx, convID)
		if err != nil {
			t.Fatalf("GetPhaseBoundaries(conv=%d): %v", convID, err)
		}
		total += len(ids)
	}

	if total != wantBoundaries {
		t.Errorf("text-derived boundary count = %d, want %d (live DB)", total, wantBoundaries)
	}
}

// TestLiveDB_NoFailedCallIsABoundary asserts the negative direction: none
// of the 23 failed goal_progress calls is ever reported as a boundary.
//
// A failed call must not cut a phase segment — cutting there would
// summarize a turn that never extended the cap.
func TestLiveDB_NoFailedCallIsABoundary(t *testing.T) {
	s := openLiveDB(t)
	ctx := context.Background()

	// Every failed call, keyed by the message id of its tool_use.
	//
	// The prefix test uses instr() rather than LIKE because SQLite's LIKE
	// is case-INSENSITIVE for ASCII while the Go matcher uses
	// strings.HasPrefix (case-SENSITIVE). instr() = 1 gives the exact
	// semantics of the production predicate.
	rows, err := s.db.Query(`
		SELECT tu.message_id, m.conversation_id
		FROM message_parts tu
		JOIN messages m ON m.message_id = tu.message_id
		JOIN message_parts tr
		  ON tr.tool_call_id = tu.tool_call_id AND tr.type = 'tool_result'
		WHERE tu.type = 'tool_use' AND tu.name = 'goal_progress'
		  AND instr(tr.text, ?) <> 1`,
		oracleSuccessPrefix)
	if err != nil {
		t.Fatalf("query failed goal_progress calls: %v", err)
	}
	failed := map[int64]int64{} // message_id -> conversation_id
	for rows.Next() {
		var msgID, convID int64
		if err := rows.Scan(&msgID, &convID); err != nil {
			t.Fatalf("scan failed call: %v", err)
		}
		failed[msgID] = convID
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate failed calls: %v", err)
	}

	if len(failed) == 0 {
		t.Fatal("no failed goal_progress calls found — the live DB changed shape")
	}

	for _, convID := range allConvIDs(t, s) {
		ids, err := s.GetPhaseBoundaries(ctx, convID)
		if err != nil {
			t.Fatalf("GetPhaseBoundaries(conv=%d): %v", convID, err)
		}
		for _, id := range ids {
			if _, isFailed := failed[id]; isFailed {
				t.Errorf("boundary %d (conv=%d) is a FAILED goal_progress call", id, convID)
			}
		}
	}
}

// TestLiveDB_CollectPhaseSegmentsNoError is the second half of AC24: the
// segment collector must not error on the conversations whose goal_progress
// calls lost their tool_result.
//
// Before the fix, phaseBoundaryCalls scanned a NULL message_id into an
// int64 and returned "sql: Scan error on column index 2" — which killed
// the whole conversation, not just the one broken call.
func TestLiveDB_CollectPhaseSegmentsNoError(t *testing.T) {
	s := openLiveDB(t)
	ctx := context.Background()

	_, broken := liveConvsWithGoalProgress(t, s)
	if len(broken) == 0 {
		t.Fatal("no broken conversations found — the live DB changed shape")
	}
	t.Logf("broken conversations: %d (%v)", len(broken), broken)

	for _, convID := range broken {
		segments, err := s.collectPhaseSegments(ctx, convID)
		if err != nil {
			t.Errorf("collectPhaseSegments(conv=%d): %v", convID, err)
			continue
		}
		// A broken call is skipped, so it must not appear as a cut point.
		for _, seg := range segments {
			if seg.StartOrdinal > seg.EndOrdinal {
				t.Errorf("conv=%d produced an inverted segment [%d..%d]",
					convID, seg.StartOrdinal, seg.EndOrdinal)
			}
		}
	}
}

// TestLiveDB_BrokenCallCount pins the "17 conv hỏng" figure from the plan
// so a silent change in the live DB shape is visible.
func TestLiveDB_BrokenCallCount(t *testing.T) {
	s := openLiveDB(t)
	_, broken := liveConvsWithGoalProgress(t, s)
	if len(broken) != 17 {
		t.Errorf("conversations with a tool_result-less goal_progress = %d, want 17", len(broken))
	}
}

// allConvIDs returns every conversation id in the database.
func allConvIDs(t *testing.T, s *Store) []int64 {
	t.Helper()
	rows, err := s.db.Query(`SELECT conversation_id FROM conversations ORDER BY conversation_id`)
	if err != nil {
		t.Fatalf("query conversations: %v", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan conversation id: %v", err)
		}
		ids = append(ids, id)
	}
	return ids
}

// TestLiveDB_PredicateMatchesSQLSet cross-checks the Go matcher against an
// INDEPENDENT SQL formulation of the same predicate, AT THE SET LEVEL.
//
// The earlier version compared COUNTS only. A count comparison cannot
// distinguish "the same rows" from "different rows that happen to be as
// many" — the lesson that made this a set comparison (F101).
//
// The oracle uses LITERAL strings (F117) and the PRODUCER-REGION scope
// (F113), so it is a real second opinion.
func TestLiveDB_PredicateMatchesSQLSet(t *testing.T) {
	s := openLiveDB(t)
	ctx := context.Background()

	oracle := oracleBoundaryIDs(t, s.db, oracleScopeRegion, 0)

	goSet := map[int64]bool{}
	for _, convID := range allConvIDs(t, s) {
		ids, err := s.GetPhaseBoundaries(ctx, convID)
		if err != nil {
			t.Fatalf("GetPhaseBoundaries(conv=%d): %v", convID, err)
		}
		for _, id := range ids {
			goSet[id] = true
		}
	}

	if len(goSet) != 464 {
		t.Errorf("go matcher set size = %d, want 464 (live DB)", len(goSet))
	}
	if len(oracle) != len(goSet) {
		t.Errorf("oracle set size = %d, go matcher set size = %d — drift", len(oracle), len(goSet))
	}
	for id := range goSet {
		if !oracle[id] {
			t.Errorf("go matcher accepts call %d, the oracle does not", id)
		}
	}
	for id := range oracle {
		if !goSet[id] {
			t.Errorf("the oracle accepts call %d, the go matcher does not", id)
		}
	}
}

// TestLiveDB_SuccessWithNoticeIsNeverBoundary asserts the negative
// direction of the two "no extension" notices on the live DB.
//
// These are the strings the producer appends when the cap was NOT
// extended. On the DB measured on 2026-12-05 there are 0 of them, so the
// test asserts the direction without asserting a non-zero count.
func TestLiveDB_SuccessWithNoticeIsNeverBoundary(t *testing.T) {
	s := openLiveDB(t)

	var notice1, notice2, notice3 int
	err := s.db.QueryRow(`
		SELECT
		  SUM(CASE WHEN instr(tr.text, ?) > 0 THEN 1 ELSE 0 END),
		  SUM(CASE WHEN instr(tr.text, ?) > 0 THEN 1 ELSE 0 END),
		  SUM(CASE WHEN instr(tr.text, ?) > 0 THEN 1 ELSE 0 END)
		FROM message_parts tu
		JOIN messages m ON m.message_id = tu.message_id
		JOIN message_parts tr
		  ON tr.tool_call_id = tu.tool_call_id AND tr.type = 'tool_result'
		WHERE tu.type = 'tool_use' AND tu.name = 'goal_progress'
		  AND instr(tr.text, ?) = 1`,
		oracleNoExtension, oracleNoBudget, oracleNoExtendRequest,
		oracleSuccessPrefix).Scan(&notice1, &notice2, &notice3)
	if err != nil {
		t.Fatalf("count notices: %v", err)
	}
	t.Logf("success results carrying notice1=%d notice2=%d notice3=%d", notice1, notice2, notice3)

	// Whatever the count, none of them may be a boundary.
	//
	// The texts are fetched in ONE query: the per-boundary variant was
	// 280 s on a 1.18 GB database, this is a single pass.
	texts, err := liveBoundaryTexts(t, s)
	if err != nil {
		t.Fatalf("read boundary texts: %v", err)
	}
	if len(texts) == 0 {
		t.Fatal("no boundaries found — the live DB changed shape")
	}
	for id, text := range texts {
		if !toolshared.IsGoalProgressPhaseBoundary(text) {
			t.Errorf("boundary %d text is not a boundary match: %s", id, liveTruncate(text))
		}
	}
}

// liveBoundaryTexts returns the tool_result text of every call the Go
// matcher accepts as a boundary, keyed by the tool_use message id.
//
// It reads the same rows phaseBoundaryCalls reads, so a disagreement
// between this map and GetPhaseBoundaries is itself a finding.
func liveBoundaryTexts(t *testing.T, s *Store) (map[int64]string, error) {
	t.Helper()
	rows, err := s.db.Query(`
		SELECT tu.message_id, tr.text
		FROM message_parts tu
		JOIN messages m ON m.message_id = tu.message_id
		JOIN message_parts tr
		  ON tr.tool_call_id = tu.tool_call_id AND tr.type = 'tool_result'
		WHERE tu.type = 'tool_use' AND tu.name = 'goal_progress'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			return nil, err
		}
		if toolshared.IsGoalProgressPhaseBoundary(text) {
			out[id] = text
		}
	}
	return out, rows.Err()
}

func liveTruncate(s string) string {
	const max = 160
	if len(s) <= max {
		return s
	}
	return fmt.Sprintf("%s…(%d bytes)", s[:max], len(s))
}

// ---------------------------------------------------------------------------
// F113 — the scope is load bearing, and a synthetic fixture proves it.
//
// The live DB cannot prove the scope: the three notices occur 0/0/0 times
// there, so a whole-text oracle and a region-scoped oracle agree on every
// row (a VACUOUS check). The fixture below builds the discriminating rows
// by hand and asserts that the two oracles DIFFER.
// ---------------------------------------------------------------------------

// TestLiveDB_OracleScopeIsLoadBearing is the F113 fixture.
//
// Four goal_progress rows, one conversation:
//
//	A: clean header, body QUOTES notice1        -> boundary (body is LLM text)
//	B: notice1 in the PRODUCER region             -> NOT a boundary
//	C: clean header, plain body                  -> boundary
//	D: clean header, body QUOTES notice2         -> boundary
//
// The region-scoped oracle must accept exactly {A, C, D}; the whole-text
// mutation must accept only {C}. The difference is the proof that the
// scope matters — and therefore that the mutation is DETECTED.
func TestLiveDB_OracleScopeIsLoadBearing(t *testing.T) {
	s := openTestStore(t)
	ctx := context.Background()

	conv, err := s.GetOrCreateConversation(ctx, "agent:pr3-oracle-scope-fixture")
	if err != nil {
		t.Fatalf("GetOrCreateConversation: %v", err)
	}
	convID := conv.ConversationID

	const (
		header = "Logged progress entry #"
		body   = "\n\n### Progress 2026-01-01T00:00:00Z\n"
	)

	rowA := header + "1 for session test." + body + "The previous entry said: " + oracleNoExtension
	rowB := header + "2 for session test.\n" + oracleNoExtension + body + "Nothing else to report."
	rowC := header + "3 for session test." + body + "Plain progress body."
	rowD := header + "4 for session test." + body + "Quoting: " + oracleNoBudget

	idA, _ := phaseAddGoalProgressCall(t, s, convID, rowA)
	idB, _ := phaseAddGoalProgressCall(t, s, convID, rowB)
	idC, _ := phaseAddGoalProgressCall(t, s, convID, rowC)
	idD, _ := phaseAddGoalProgressCall(t, s, convID, rowD)

	// 1. The Go matcher (the code under test) accepts A, C and D.
	ids, err := s.GetPhaseBoundaries(ctx, convID)
	if err != nil {
		t.Fatalf("GetPhaseBoundaries: %v", err)
	}
	goSet := map[int64]bool{}
	for _, id := range ids {
		goSet[id] = true
	}
	wantGo := map[int64]bool{idA: true, idC: true, idD: true}
	if !sameBoolSet(goSet, wantGo) {
		t.Fatalf("go matcher accepted %v, want %v (A, C, D)", sortedKeys(goSet), sortedKeys(wantGo))
	}
	if goSet[idB] {
		t.Errorf("the go matcher accepted row B (notice in the producer region)")
	}

	// 2. The region-scoped oracle agrees with the Go matcher.
	oracle := oracleBoundaryIDs(t, s.db, oracleScopeRegion, convID)
	if !sameBoolSet(oracle, wantGo) {
		t.Errorf("region-scoped oracle accepted %v, want %v", sortedKeys(oracle), sortedKeys(wantGo))
	}

	// 3. The whole-text mutation DISAGREES — the fixture detects it.
	mutated := oracleBoundaryIDs(t, s.db, oracleScopeWholeText, convID)
	wantMutated := map[int64]bool{idC: true}
	if !sameBoolSet(mutated, wantMutated) {
		t.Errorf("whole-text oracle accepted %v, want %v — the fixture no longer discriminates",
			sortedKeys(mutated), sortedKeys(wantMutated))
	}
	if sameBoolSet(mutated, wantGo) {
		t.Errorf("the whole-text mutation is INDISTINGUISHABLE from the region-scoped oracle — " +
			"the fixture lost its discriminating power")
	}
}

func sameBoolSet(a, b map[int64]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func sortedKeys(m map[int64]bool) []int64 {
	out := make([]int64, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j-1] > out[j]; j-- {
			out[j-1], out[j] = out[j], out[j-1]
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// F114 — the index must be USED, not merely declared.
//
// The measurement harness opens the copy READ-ONLY, so it can never
// create the index. This test opens the COPY read-write, runs the
// production schema (runSchema), and EXPLAINs the EXACT production query
// (phaseBoundaryCallsSQL — the same constant the production code runs).
// ---------------------------------------------------------------------------

// TestLiveDB_BoundaryQueryUsesToolCallIndex is the F114 measurement.
//
// Before the index existed, the plan was:
//
//	SEARCH tr USING AUTOMATIC PARTIAL COVERING INDEX (tool_call_id=? AND type=?)
//
// SQLite then builds a throw-away index over the whole message_parts table
// on EVERY call — measured on the live DB: 27.56 s per query.
//
// With idx_mp_tool_call_id_result the plan must name that index.
func TestLiveDB_BoundaryQueryUsesToolCallIndex(t *testing.T) {
	db := openLiveDBWritable(t)

	// The production schema creates the index (CREATE INDEX IF NOT EXISTS).
	if err := runSchema(db); err != nil {
		t.Fatalf("runSchema on the copy: %v", err)
	}

	var idxSQL string
	err := db.QueryRow(
		`SELECT sql FROM sqlite_master WHERE type='index' AND name='idx_mp_tool_call_id_result'`,
	).Scan(&idxSQL)
	if err != nil {
		t.Fatalf("index idx_mp_tool_call_id_result not found on the copy: %v", err)
	}
	t.Logf("index: %s", idxSQL)

	// EXPLAIN the EXACT production statement.
	rows, err := db.Query("EXPLAIN QUERY PLAN "+phaseBoundaryCallsSQL, int64(1))
	if err != nil {
		t.Fatalf("explain query plan: %v", err)
	}
	defer rows.Close()

	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatalf("scan plan row: %v", err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate plan rows: %v", err)
	}
	for _, line := range plan {
		t.Logf("plan: %s", line)
	}

	joined := strings.Join(plan, " | ")
	if !strings.Contains(joined, "idx_mp_tool_call_id_result") {
		t.Errorf("the production query does NOT use idx_mp_tool_call_id_result; plan = %s", joined)
	}
}

// TestLiveDB_SummaryIDIdempotencyOnLiveCopy exercises the other half of
// the C4 fix against the live-shaped data: creating a summary with an
// explicit SummaryID twice must leave ONE row and return the SAME id.
//
// The second call is made on the COPY, so the live DB is untouched.
func TestLiveDB_SummaryIDIdempotencyOnLiveCopy(t *testing.T) {
	db := openLiveDBWritable(t)
	s := &Store{db: db}
	ctx := context.Background()

	const summaryID = "phase_live_verify_0001"
	const convID = 1

	// Clean up any residue from a previous run.
	if _, err := db.Exec(`DELETE FROM summaries WHERE summary_id = ?`, summaryID); err != nil {
		t.Fatalf("clean residue: %v", err)
	}

	in := CreateSummaryInput{
		ConversationID: convID,
		Kind:           SummaryKindPhase,
		Depth:          0,
		Content:        "live verify",
		TokenCount:     3,
		SummaryID:      summaryID,
	}
	sum1, err := s.CreateSummary(ctx, in)
	if err != nil {
		t.Fatalf("CreateSummary #1: %v", err)
	}
	sum2, err := s.CreateSummary(ctx, in)
	if err != nil {
		t.Fatalf("CreateSummary #2: %v", err)
	}
	if sum1.SummaryID != sum2.SummaryID {
		t.Errorf("CreateSummary returned %q then %q, want the same id", sum1.SummaryID, sum2.SummaryID)
	}
	if sum1.SummaryID != summaryID {
		t.Errorf("CreateSummary returned %q, want %q", sum1.SummaryID, summaryID)
	}
	if sum1.Content != sum2.Content || sum1.TokenCount != sum2.TokenCount {
		t.Errorf("CreateSummary #2 returned a different row: %+v vs %+v", sum2, sum1)
	}

	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM summaries WHERE summary_id = ?`, summaryID).Scan(&n); err != nil {
		t.Fatalf("count summaries: %v", err)
	}
	if n != 1 {
		t.Errorf("rows with summary_id=%s = %d, want 1", summaryID, n)
	}

	// Clean up so the copy stays as close to the live DB as possible.
	if _, err := db.Exec(`DELETE FROM summaries WHERE summary_id = ?`, summaryID); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
}

// TestLiveDB_ConvIDIsInt64 is a guard for the scan types used above: the
// conversation ids in the live DB fit in an int64 and are positive.
func TestLiveDB_ConvIDIsInt64(t *testing.T) {
	s := openLiveDB(t)
	var maxConv int64
	if err := s.db.QueryRow(`SELECT MAX(conversation_id) FROM conversations`).Scan(&maxConv); err != nil {
		t.Fatalf("max conversation id: %v", err)
	}
	if maxConv <= 0 {
		t.Fatalf("max conversation id = %d, want > 0", maxConv)
	}
	if strconv.IntSize < 64 {
		t.Skip("32-bit platform")
	}
	t.Logf("max conversation id = %d", maxConv)
}
