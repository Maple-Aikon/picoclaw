package agent

import (
	"sort"
	"strings"
	"testing"

	"github.com/sipeed/picoclaw/pkg/agent/goal"
)

// F2.12 regression guard - lifecycle HINT text vs the REAL tool schema.
//
// Bug class: the OPEN-phase hint told the model that complete_goal needs
// "Required args: name (goal id), summary (...)", but CompleteGoalTool's
// schema declares only summary (properties={summary}, required=[summary}).
// The runtime validator rejects unknown keys by default
// (pkg/tools/validate.go - allowsAdditional() returns false when
// "additionalProperties" is absent), so a model that follows the hint
// literally sends name + summary and gets: unexpected property "name".
// The FINAL phase call then fails.
//
// The hint text and the JSON schema are TWO layers that must agree. There
// is no compiler between them, so this test is the enforcement point.
//
// Two invariants, both derived from the runtime validator:
//  1. Every argument the hint documents for tool T must exist in T's
//     schema properties - otherwise the call is REJECTED with
//     "unexpected property".
//  2. Every argument the schema marks required for tool T must be
//     documented in T's hint clause - otherwise the model may omit it and
//     get "missing required property".
//
// Invariant 1 is the one that catches F2.12; invariant 2 is the mirror.
//
// NOTE: this file deliberately uses no backslash escapes in Go string
// literals (no regex, no explicit newline literals). The payload channel
// that wrote it can turn a backslash-n sequence into a real newline,
// which silently breaks the file. Everything below is plain rune
// arithmetic instead.

// lifecycleToolCase pairs a lifecycle tool with the hint text that
// documents its arguments.
type lifecycleToolCase struct {
	tool   string
	schema map[string]any
	hint   string
}

// lifecycleSchemaProps returns the properties map of a tool schema.
func lifecycleSchemaProps(t *testing.T, schema map[string]any, tool string) map[string]any {
	t.Helper()
	raw, ok := schema["properties"]
	if !ok {
		t.Fatalf("%s: schema has no properties", tool)
	}
	props, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("%s: schema properties is %T, want map[string]any", tool, raw)
	}
	return props
}

// lifecycleSchemaRequired returns the required list of a tool schema.
func lifecycleSchemaRequired(t *testing.T, schema map[string]any, tool string) []string {
	t.Helper()
	raw, ok := schema["required"]
	if !ok {
		return nil
	}
	switch v := raw.(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		t.Fatalf("%s: schema required is %T, want []string or []any", tool, raw)
		return nil
	}
}

// lifecycleSplitLines splits text into lines without using an escape
// sequence in a Go string literal.
func lifecycleSplitLines(s string) []string {
	return strings.Split(s, string(rune(10)))
}

// lifecycleIsIdentRune reports whether r can appear in an argument name.
func lifecycleIsIdentRune(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z':
		return true
	case r >= 'A' && r <= 'Z':
		return true
	case r >= '0' && r <= '9':
		return true
	case r == '_':
		return true
	}
	return false
}

// lifecycleLeadingIdent returns the identifier at the start of s, skipping
// leading spaces. It stops at the first rune that cannot be part of an
// identifier, so "summary (1-1000 chars" yields "summary".
func lifecycleLeadingIdent(s string) string {
	trimmed := strings.TrimLeft(s, " 	")
	idx := 0
	for _, r := range trimmed {
		if !lifecycleIsIdentRune(r) {
			break
		}
		idx += len(string(r))
	}
	return trimmed[:idx]
}

// lifecycleArgVocabulary is the closed set of every argument name any
// lifecycle tool accepts. A token in a hint clause is only treated as a
// documented argument if it is in this vocabulary - otherwise ordinary
// English words ("chars", "final", "written") would be misread as
// arguments.
func lifecycleArgVocabulary(t *testing.T) map[string]bool {
	t.Helper()
	schemas := map[string]map[string]any{
		"set_goal":      goal.NewSetGoalTool(t.TempDir()).Parameters(),
		"view_goal":     goal.NewViewGoalTool(t.TempDir()).Parameters(),
		"goal_progress": goal.NewGoalProgressTool(t.TempDir()).Parameters(),
		"complete_goal": goal.NewCompleteGoalTool(t.TempDir()).Parameters(),
	}
	vocab := map[string]bool{}
	for name, schema := range schemas {
		for prop := range lifecycleSchemaProps(t, schema, name) {
			vocab[prop] = true
		}
	}
	return vocab
}

// lifecycleRequiredClause finds the "Required args:" / "Required field:" /
// "Required fields:" clause on a line and returns the text after the
// colon. It returns ok=false when the line has no such clause.
func lifecycleRequiredClause(line string) (string, bool) {
	lower := strings.ToLower(line)
	markers := []string{"required args:", "required arg:", "required fields:", "required field:"}
	for _, marker := range markers {
		idx := strings.Index(lower, marker)
		if idx < 0 {
			continue
		}
		rest := line[idx+len(marker):]
		if nl := strings.Index(rest, string(rune(10))); nl >= 0 {
			rest = rest[:nl]
		}
		return rest, true
	}
	return "", false
}

// lifecycleDocumentedArgs extracts the argument names a hint documents for
// one tool. Two shapes are supported:
//
//   - an inline "Required args: a, b, c." clause on the tool's own line
//     (OPEN and CHECKPOINT hints)
//   - the SET hint's argument table (one row per argument, with the type
//     in the second column)
//
// It returns nil when the hint documents no explicit clause for the tool
// (the FINAL hint says "with a summary" in prose, without an arg list).
func lifecycleDocumentedArgs(t *testing.T, tool, hint string, vocab map[string]bool) []string {
	t.Helper()
	seen := map[string]bool{}

	if tool == "set_goal" {
		for _, line := range lifecycleSplitLines(hint) {
			fields := strings.Fields(line)
			if len(fields) < 3 {
				continue
			}
			if fields[1] != "string" && fields[1] != "string[]" {
				continue
			}
			if fields[2] != "REQUIRED" && fields[2] != "optional" {
				continue
			}
			seen[fields[0]] = true
		}
		return lifecycleSortedKeys(seen)
	}

	for _, line := range lifecycleSplitLines(hint) {
		if !strings.Contains(line, tool) {
			continue
		}
		clause, ok := lifecycleRequiredClause(line)
		if !ok {
			continue
		}
		for _, part := range strings.Split(clause, ",") {
			ident := lifecycleLeadingIdent(part)
			if ident != "" && vocab[ident] {
				seen[ident] = true
			}
		}
	}
	return lifecycleSortedKeys(seen)
}

// lifecycleSortedKeys returns map keys in a stable order so failures are
// readable.
func lifecycleSortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// lifecycleSortedProps returns schema property names in a stable order.
func lifecycleSortedProps(props map[string]any) []string {
	out := make([]string, 0, len(props))
	for k := range props {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// lifecycleContains reports whether needle is in haystack.
func lifecycleContains(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}

// lifecycleHintCases builds the (tool, schema, hint) matrix for every
// phase hint that documents lifecycle tool arguments.
func lifecycleHintCases(t *testing.T) []lifecycleToolCase {
	t.Helper()
	openHint := goalPhaseOpenHintContributor(PromptBuildRequest{GoalPhase: string(GoalPhaseOpen)})
	if openHint == nil {
		t.Fatal("OPEN hint contributor returned nil")
	}
	checkpointHint := goalPhaseCheckpointHintContributor(PromptBuildRequest{
		GoalPhase: string(GoalPhaseCheckpoint),
		Iteration: 5,
	})
	if checkpointHint == nil {
		t.Fatal("CHECKPOINT hint contributor returned nil")
	}
	setHint := goalPhaseSetHintContributor(PromptBuildRequest{
		GoalPhase: string(GoalPhaseSet),
		Iteration: 1,
	})
	if setHint == nil {
		t.Fatal("SET hint contributor returned nil")
	}
	finalHint := goalPhaseFinalHintContributor(PromptBuildRequest{
		GoalPhase: string(GoalPhaseFinal),
	})
	if finalHint == nil {
		t.Fatal("FINAL hint contributor returned nil")
	}

	return []lifecycleToolCase{
		{
			tool:   "set_goal",
			schema: goal.NewSetGoalTool(t.TempDir()).Parameters(),
			hint:   setHint.Content,
		},
		{
			tool:   "goal_progress",
			schema: goal.NewGoalProgressTool(t.TempDir()).Parameters(),
			hint:   checkpointHint.Content,
		},
		{
			tool:   "complete_goal",
			schema: goal.NewCompleteGoalTool(t.TempDir()).Parameters(),
			hint:   openHint.Content,
		},
		{
			tool:   "complete_goal",
			schema: goal.NewCompleteGoalTool(t.TempDir()).Parameters(),
			hint:   checkpointHint.Content,
		},
		{
			tool:   "complete_goal",
			schema: goal.NewCompleteGoalTool(t.TempDir()).Parameters(),
			hint:   finalHint.Content,
		},
	}
}

// TestLifecycleHintArgsMatchSchema is the F2.12 guard.
//
// Before the fix, the OPEN hint documented "name (goal id)" for
// complete_goal. name is not a complete_goal property, so the runtime
// validator rejected the call with: unexpected property "name".
func TestLifecycleHintArgsMatchSchema(t *testing.T) {
	vocab := lifecycleArgVocabulary(t)

	for _, tc := range lifecycleHintCases(t) {
		t.Run(tc.tool, func(t *testing.T) {
			props := lifecycleSchemaProps(t, tc.schema, tc.tool)
			required := lifecycleSchemaRequired(t, tc.schema, tc.tool)
			documented := lifecycleDocumentedArgs(t, tc.tool, tc.hint, vocab)

			if len(documented) == 0 {
				// The hint does not spell out an argument list for this
				// tool (FINAL hint uses prose). Nothing to cross-check.
				return
			}

			// Invariant 1 - documented args must be ACCEPTED by the schema.
			for _, arg := range documented {
				if _, ok := props[arg]; !ok {
					t.Errorf("hint documents arg %q for %s, but the schema properties are %v - "+
						"a model following the hint sends an unknown key and the runtime "+
						"rejects it with an unexpected-property error",
						arg, tc.tool, lifecycleSortedProps(props))
				}
			}

			// Invariant 2 - every schema-required arg must be documented.
			for _, arg := range required {
				if !lifecycleContains(documented, arg) {
					t.Errorf("schema marks %q as required for %s, but the hint documents only %v - "+
						"the model may omit it and gets a missing-required-property error",
						arg, tc.tool, documented)
				}
			}
		})
	}
}

// TestOpenHintCompleteGoalDoesNotMentionNameArg is the narrow,
// human-readable regression for F2.12 itself: the OPEN hint must not tell
// the model to pass a goal id to complete_goal.
func TestOpenHintCompleteGoalDoesNotMentionNameArg(t *testing.T) {
	part := goalPhaseOpenHintContributor(PromptBuildRequest{GoalPhase: string(GoalPhaseOpen)})
	if part == nil {
		t.Fatal("expected hint part for Open phase")
	}
	if strings.Contains(part.Content, "name (goal id)") {
		t.Errorf("OPEN hint still advertises a bogus name argument for complete_goal: " +
			"the schema accepts only summary - the call would fail with an " +
			"unexpected-property error")
	}
}
