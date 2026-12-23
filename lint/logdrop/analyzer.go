// Package logdrop reports error branches that log a failure and then hide it
// from the caller.
//
// nilerr does not cover this: it skips any branch that passes the error to a
// call, and a log call is one. The check applies only where the function
// could have returned the error. A function with no error result, such as an
// HTTP handler or a worker loop, has nowhere else to send it, so logging is
// its handling. A return of a different, non-nil error still tells the
// caller about the failure and is not reported.
//
// A continue or break is reported only when the statement right after the
// loop or switch it leaves returns a nil error, so a retry loop that gives up
// with an error is not, and neither is a labeled branch, which may jump past
// that return. A function that mentions its named error result anywhere is
// not checked: an earlier assignment or a deferred handler can make the
// function return a failure even where the branch returns nil.
//
// Only the standard log and log/slog packages count as loggers. An error
// copied to another variable before the branch is not followed.
package logdrop

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/edge"
	"golang.org/x/tools/go/ast/inspector"

	"go.kenn.io/kit/lint/internal/calltarget"
	"go.kenn.io/kit/lint/internal/errbranch"
)

// Analyzer reports errors used only for logging before the function reports success.
var Analyzer = &analysis.Analyzer{
	Name:     "logdrop",
	Doc:      "reports error branches that only log the error before the function reports success",
	Requires: []*analysis.Analyzer{inspect.Analyzer, calltarget.Analyzer},
	Run:      run,
}

func run(pass *analysis.Pass) (any, error) {
	root := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector).Root()
	info := pass.TypesInfo
	targets := calltarget.Of(pass)
	for branch := range root.Preorder((*ast.IfStmt)(nil)) {
		stmt := branch.Node().(*ast.IfStmt)
		v := errbranch.CheckedError(info, stmt.Cond)
		if v == nil {
			continue
		}
		exit, fallible := errbranch.ExitOf(info, branch, v)
		if !fallible {
			continue
		}
		switch exit {
		case errbranch.NilError, errbranch.BareReturn:
		case errbranch.Skip:
			if !errbranch.SucceedsAfterSkip(info, branch, v) {
				continue
			}
		default:
			continue
		}
		logged := false
		for use := range branch.Child(stmt.Body).Preorder((*ast.Ident)(nil)) {
			if info.Uses[use.Node().(*ast.Ident)] != v || !errbranch.Reads(use) {
				continue
			}
			logged = isLogged(info, targets, use)
			if !logged {
				break
			}
		}
		if logged && !errbranch.ReadByClosure(info, branch, v) && !errbranch.UsesErrorResult(info, branch) {
			pass.Reportf(stmt.Pos(), "logging discards %s on exit; return or wrap %s with context", v.Name(), v.Name())
		}
	}
	return nil, nil
}

// isLogged follows a use of the error outward through err.Error(), string
// concatenation, fmt formatting, and slog attributes. The use is logged only
// when that chain ends as an argument of a standard logger.
func isLogged(info *types.Info, targets calltarget.Resolver, use inspector.Cursor) bool {
	value := use.UnparenEnclosing()
	if value.ParentEdgeKind() == edge.SelectorExpr_X {
		method := value.Parent()
		invoked := method.UnparenEnclosing()
		if method.Node().(*ast.SelectorExpr).Sel.Name != "Error" || invoked.ParentEdgeKind() != edge.CallExpr_Fun {
			return false
		}
		value = invoked.Parent().UnparenEnclosing()
	}
	for {
		parent := value.Parent()
		switch value.ParentEdgeKind() {
		case edge.BinaryExpr_X, edge.BinaryExpr_Y:
			if parent.Node().(*ast.BinaryExpr).Op != token.ADD {
				return false
			}
		case edge.CallExpr_Args:
			fn := targets.Func(info, parent.Node().(*ast.CallExpr))
			if fn == nil || fn.Pkg() == nil {
				return false
			}
			if !formats(fn) {
				return logs(fn)
			}
		default:
			return false
		}
		value = parent.UnparenEnclosing()
	}
}

// formats reports whether fn only builds a message or attribute from its
// arguments, so its result decides where the error goes.
func formats(fn *types.Func) bool {
	if fn.Signature().Recv() != nil {
		return false
	}
	switch fn.Pkg().Path() {
	case "fmt":
		switch fn.Name() {
		case "Sprint", "Sprintf", "Sprintln", "Errorf":
			return true
		}
	case "log/slog":
		switch fn.Name() {
		case "Any", "String", "Group":
			return true
		}
	}
	return false
}

func logs(fn *types.Func) bool {
	switch fn.Pkg().Path() {
	case "log":
		switch fn.Name() {
		case "Print", "Printf", "Println", "Output":
			return true
		}
	case "log/slog":
		switch fn.Name() {
		case "Debug", "Info", "Warn", "Error", "DebugContext", "InfoContext", "WarnContext", "ErrorContext", "Log", "LogAttrs":
			// Handler.Handle and custom loggers are outside this check.
			recv := fn.Signature().Recv()
			return recv == nil || types.TypeString(recv.Type(), nil) == "*log/slog.Logger"
		}
	}
	return false
}
