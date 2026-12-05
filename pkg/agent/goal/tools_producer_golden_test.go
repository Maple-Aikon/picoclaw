package goal

// PR3 §R.23 (F117) — GOLDEN producer contract.
//
// The live-DB verification harness contains an INDEPENDENT SQL oracle for
// the phase-boundary predicate. That oracle must NOT import the shared
// constants (pkg/tools/shared): if it did, changing a constant would
// change the producer, the Go matcher AND the oracle at once, and the
// cross-check between them would agree for the wrong reason — it would
// prove nothing.
//
// The oracle therefore pins LITERAL strings. This file is the other half of
// that contract: it pins the PRODUCER to the same literals, so that
// changing a constant breaks THIS test instead of silently invalidating
// the cross-check.
//
// Rule: if a notice is changed on purpose, update the literal HERE and the
// literal in the oracle in the SAME commit. Never update only the constant.

import (
	"strings"
	"testing"
)

// The golden literals. These are byte-for-byte what the producer must emit.
const (
	goldenSuccessPrefix   = "Logged progress entry #"
	goldenNoExtension     = "No further extension is possible this turn."
	goldenNoBudget        = "Progress recorded, but no iteration budget was granted: "
	goldenNoExtendRequest = "No iteration cap extension was requested for this call, "
	goldenBodyMarker      = "\n\n### Progress "
)

// goldenProducerText runs goal_progress with the given extender (nil = no
// extender on the context) and returns the text the tool hands to the LLM.
func goldenProducerText(t *testing.T, sessionKey string, ext *fakeExtender, args map[string]any) string {
	t.Helper()

	ws := tempWorkspace(t)
	ctx := ctxWithSession(sessionKey, "agent")
	NewSetGoalTool(ws).Execute(ctx, map[string]any{
		"name":             "golden",
		"objective":        "golden objective",
		"success_criteria": []string{"golden criterion"},
	})
	if ext != nil {
		ctx = WithIterationExtender(ctx, ext)
	}

	res := NewGoalProgressTool(ws).Execute(ctx, args)
	if res.IsError {
		t.Fatalf("goal_progress: unexpected error: %v", res.Err)
	}
	return res.ForLLM
}

// goldenProducerRegion returns the producer-controlled part of a result
// text: everything before the body marker.
func goldenProducerRegion(text string) string {
	if i := strings.Index(text, goldenBodyMarker); i >= 0 {
		return text[:i]
	}
	return text
}

// TestGoalProgressTool_ProducerTextGoldenLiterals pins the producer to the
// literal strings the live-DB oracle counts on.
//
// Four producer outcomes, four texts:
//
//	clean extend          -> header only, no notice
//	cap ceiling reached   -> "No further extension is possible this turn."
//	empty remaining_steps -> "Progress recorded, but no iteration budget ..."
//	no extender on ctx    -> "No iteration cap extension was requested ..."
func TestGoalProgressTool_ProducerTextGoldenLiterals(t *testing.T) {
	cases := []struct {
		name       string
		sessionKey string
		ext        *fakeExtender
		args       map[string]any
		wantNotice string
	}{
		{
			name:       "clean extend carries no notice",
			sessionKey: "golden-clean",
			ext:        &fakeExtender{remaining: 1, canExtend: true},
			args: map[string]any{
				"completed_steps": []string{"write code"},
				"remaining_steps": []string{"run tests"},
				"next_action":     "run tests",
			},
			wantNotice: "",
		},
		{
			name:       "cap ceiling carries the no-extension notice",
			sessionKey: "golden-ceiling",
			ext:        &fakeExtender{remaining: 5, canExtend: false},
			args: map[string]any{
				"completed_steps": []string{"write code"},
				"remaining_steps": []string{"run tests"},
				"next_action":     "run tests",
			},
			wantNotice: goldenNoExtension,
		},
		{
			name:       "empty remaining_steps carries the no-budget notice",
			sessionKey: "golden-nobudget",
			ext:        &fakeExtender{remaining: 3, canExtend: true},
			args: map[string]any{
				"completed_steps": []string{"write code"},
				"next_action":     "run tests",
			},
			wantNotice: goldenNoBudget,
		},
		{
			name:       "no extender carries the no-extend-requested notice",
			sessionKey: "golden-noextender",
			ext:        nil,
			args: map[string]any{
				"completed_steps": []string{"write code"},
				"remaining_steps": []string{"run tests"},
				"next_action":     "run tests",
			},
			wantNotice: goldenNoExtendRequest,
		},
	}

	allNotices := []string{goldenNoExtension, goldenNoBudget, goldenNoExtendRequest}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text := goldenProducerText(t, tc.sessionKey, tc.ext, tc.args)

			// 1. The header line starts with the golden success prefix.
			if !strings.HasPrefix(text, goldenSuccessPrefix) {
				t.Fatalf("result text = %q, want prefix %q", text, goldenSuccessPrefix)
			}

			// 2. The layout: the body marker separates the
			// producer-controlled region from the LLM-authored body.
			if !strings.Contains(text, goldenBodyMarker) {
				t.Fatalf("result text = %q, want the body marker %q", text, goldenBodyMarker)
			}
			region := goldenProducerRegion(text)

			// 3. The expected notice is in the producer region.
			if tc.wantNotice == "" {
				for _, n := range allNotices {
					if strings.Contains(text, n) {
						t.Errorf("clean extend carries notice %q in %q", n, text)
					}
				}
			} else if !strings.Contains(region, tc.wantNotice) {
				t.Errorf("producer region = %q, want it to contain %q", region, tc.wantNotice)
			}

			// 4. The notice is written UNDER the header, before the body:
			//    truncation cuts the TAIL, so a notice at the end could be
			//    lost and the row would look exactly like a boundary.
			if tc.wantNotice != "" {
				headerEnd := strings.Index(text, "\n")
				if headerEnd < 0 || !strings.Contains(text[headerEnd:], tc.wantNotice) {
					t.Errorf("notice %q must sit on a line AFTER the header, got %q", tc.wantNotice, text)
				}
			}
		})
	}
}
