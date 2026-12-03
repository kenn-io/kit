// Package logdrop reports error branches that log a failure and then discard it.
package logdrop

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"

	"go.kenn.io/kit/lint/internal/calltarget"
	"go.kenn.io/kit/lint/internal/errbranch"
)

// Analyzer reports errors used only for logging before a return or continue.
var Analyzer = &analysis.Analyzer{
	Name:     "logdrop",
	Doc:      "reports error branches that only log the error before returning or continuing",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

func run(pass *analysis.Pass) (any, error) {
	root := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector).Root()
	targets := calltarget.New(root, pass.TypesInfo)
	for branch := range root.Preorder((*ast.IfStmt)(nil)) {
		stmt := branch.Node().(*ast.IfStmt)
		v := errbranch.CheckedError(pass.TypesInfo, stmt.Cond)
		if v == nil || !errbranch.DropsOnExit(pass.TypesInfo, branch, v) {
			continue
		}
		logged := false
		for use := range branch.Child(stmt.Body).Preorder((*ast.Ident)(nil)) {
			if pass.TypesInfo.Uses[use.Node().(*ast.Ident)] != v {
				continue
			}
			logged = isLogged(pass.TypesInfo, targets, use)
			if !logged {
				break
			}
		}
		if logged {
			pass.Reportf(stmt.Pos(), "logging discards %s on exit; return or wrap %s with context", v.Name(), v.Name())
		}
	}
	return nil, nil
}

func isLogged(info *types.Info, targets calltarget.Resolver, use inspector.Cursor) bool {
	// Accept err.Error() as well as err when passed directly to a logger.
	parent := use.UnparenEnclosing().Parent()
	if sel, ok := parent.Node().(*ast.SelectorExpr); ok && sel.Sel.Name == "Error" {
		call := parent.UnparenEnclosing().Parent()
		if invoke, ok := call.Node().(*ast.CallExpr); !ok || ast.Unparen(invoke.Fun) != sel {
			return false
		}
		parent = call.UnparenEnclosing().Parent()
	}
	call, ok := parent.Node().(*ast.CallExpr)
	if !ok {
		return false
	}
	fn := targets.Func(info, call)
	// An inline attribute belongs to the logger only when passed to it.
	if fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "log/slog" && fn.Name() == "Any" {
		outer, ok := parent.UnparenEnclosing().Parent().Node().(*ast.CallExpr)
		if !ok {
			return false
		}
		fn = targets.Func(info, outer)
	}
	if fn == nil || fn.Pkg() == nil {
		return false
	}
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
