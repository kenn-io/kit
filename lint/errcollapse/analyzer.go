// Package errcollapse reports branches that conflate a failure with another outcome.
//
// The check covers the exits nilerr leaves alone. nilerr already reports
// `if err != nil || cond { return nil }` in a function that returns an error,
// so a return whose error results are all nil is left to it. This analyzer
// reports a return of a non-error value or of a different error, and a
// continue or break.
//
// Two shapes are left out on purpose. An error held in a struct field
// (`s.err != nil || cond`) can be read by any holder of the struct, so no
// local exit proves it was dropped. A continue or break is reported only
// when the error is declared inside the loop or switch it leaves; deciding
// whether a longer-lived variable is read again needs data flow.
package errcollapse

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/edge"
	"golang.org/x/tools/go/ast/inspector"

	"go.kenn.io/kit/lint/internal/errbranch"
)

// Analyzer reports error guards combined with an unrelated alternative.
var Analyzer = &analysis.Analyzer{
	Name:     "errcollapse",
	Doc:      "reports error checks combined with another condition that discard the error",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

func run(pass *analysis.Pass) (any, error) {
	root := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector).Root()
	info := pass.TypesInfo
	for branch := range root.Preorder((*ast.IfStmt)(nil)) {
		stmt := branch.Node().(*ast.IfStmt)
		if or, ok := ast.Unparen(stmt.Cond).(*ast.BinaryExpr); !ok || or.Op != token.LOR {
			continue
		}
		// A chain of only error checks has no domain outcome to confuse
		// with the failure, whatever its length or grouping.
		var guarded []*types.Var
		domain := false
		for _, operand := range disjuncts(stmt.Cond, nil) {
			switch checked := errbranch.NonNilError(info, operand).(type) {
			case nil:
				domain = true
			case *ast.Ident:
				if v, ok := info.Uses[checked].(*types.Var); ok {
					guarded = append(guarded, v)
				}
			}
		}
		if !domain || len(guarded) == 0 {
			continue
		}
		for use := range branch.Child(stmt.Body).Preorder((*ast.Ident)(nil)) {
			// Overwriting the error does not read it.
			if use.ParentEdgeKind() == edge.AssignStmt_Lhs {
				continue
			}
			if i := slices.Index(guarded, varOf(info, use)); i >= 0 {
				guarded = slices.Delete(guarded, i, i+1)
			}
		}
		for _, v := range guarded {
			if exit, _ := errbranch.ExitOf(info, branch, v); exit == errbranch.Kept || exit == errbranch.NilError {
				continue
			}
			if !errbranch.ReadByClosure(info, branch, v) {
				pass.Reportf(stmt.Pos(), "handle %s in its own branch first, then check the other condition", v.Name())
				break
			}
		}
	}
	return nil, nil
}

func varOf(info *types.Info, use inspector.Cursor) *types.Var {
	v, _ := info.Uses[use.Node().(*ast.Ident)].(*types.Var)
	return v
}

// disjuncts appends the operands of an || chain in source order.
func disjuncts(expr ast.Expr, out []ast.Expr) []ast.Expr {
	if or, ok := ast.Unparen(expr).(*ast.BinaryExpr); ok && or.Op == token.LOR {
		return disjuncts(or.Y, disjuncts(or.X, out))
	}
	return append(out, expr)
}
