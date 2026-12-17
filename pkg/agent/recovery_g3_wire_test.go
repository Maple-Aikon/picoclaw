// Package agent - G3 wire guard: the re-evaluation inside
// handleGoalRecovery must be guarded by the retry-attempt check.
//
// # WHY AN AST GUARD AND NOT A SUBSTRING CHECK
//
// The first version of this guard was:
//
//	if !strings.Contains(body, "rc.Attempt > 0") { t.Error(...) }
//
// That check ALSO matches the PRE-EXISTING RecallLLM block, so it passed
// even against the UNGUARDED pre-fix code - a guard that can never fail is
// worse than no guard at all, because it reads like protection while
// protecting nothing.
//
// This version checks POSITION with Go's own parser: the evaluateRecovery
// call must sit inside an if-statement whose condition reads a field named
// "Attempt" (the retry attempt index). The receiver name is NOT pinned, so
// renaming the RetryContext variable does not break the guard, but REMOVING
// the guard does.
//
// Measured 2026-12-17: FAILS against the pre-fix source, PASSES against the
// fixed source (A/B by stashing only pkg/agent/pipeline_llm.go).
package agent

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func TestTruncatedRecovery_AttemptZeroDoesNotDoubleCount(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "pipeline_llm.go", nil, 0)
	if err != nil {
		t.Fatalf("parse pipeline_llm.go: %v", err)
	}

	var fn *ast.FuncDecl
	for _, decl := range f.Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		if fd.Name.Name == "handleGoalRecovery" {
			fn = fd
			break
		}
	}
	if fn == nil {
		t.Fatal("handleGoalRecovery not found in pipeline_llm.go")
	}

	var calls []*ast.CallExpr
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ce, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, ok := ce.Fun.(*ast.Ident); ok && id.Name == "evaluateRecovery" {
			calls = append(calls, ce)
		}
		return true
	})
	if len(calls) == 0 {
		t.Fatal("handleGoalRecovery must call evaluateRecovery")
	}

	for _, call := range calls {
		if insideAttemptGuard(fn, call) {
			return
		}
	}
	t.Error("the evaluateRecovery re-evaluation inside handleGoalRecovery must be guarded by the retry-attempt check (if rc.Attempt > 0) - at attempt 0 the caller already counted this response")
}

// insideAttemptGuard reports whether call sits inside an if-statement whose
// condition reads a field named "Attempt" (position containment, not text).
func insideAttemptGuard(fn *ast.FuncDecl, call *ast.CallExpr) bool {
	guarded := false
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		ifs, ok := n.(*ast.IfStmt)
		if !ok || !conditionMentionsAttempt(ifs.Cond) {
			return true
		}
		if ifs.Pos() <= call.Pos() && call.End() <= ifs.End() {
			guarded = true
			return false
		}
		return true
	})
	return guarded
}

// conditionMentionsAttempt reports whether the condition reads a field named
// "Attempt" on any receiver.
func conditionMentionsAttempt(cond ast.Expr) bool {
	found := false
	ast.Inspect(cond, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if sel.Sel.Name == "Attempt" {
			found = true
		}
		return true
	})
	return found
}
