// Package errcollapse reports branches that conflate a failure with another outcome.
package errcollapse

import (
	"go/ast"
	"go/token"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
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
	for branch := range root.Preorder((*ast.IfStmt)(nil)) {
		stmt := branch.Node().(*ast.IfStmt)
		or, ok := ast.Unparen(stmt.Cond).(*ast.BinaryExpr)
		if !ok || or.Op != token.LOR {
			continue
		}
		other := or.Y
		errVar := errbranch.CheckedError(pass.TypesInfo, or.X)
		if errVar == nil {
			other = or.X
			errVar = errbranch.CheckedError(pass.TypesInfo, or.Y)
		}
		if errVar == nil || errbranch.NonNilError(pass.TypesInfo, other) != nil || !errbranch.DropsOnExit(branch, errVar) {
			continue
		}
		used := false
		for n := range ast.Preorder(stmt.Body) {
			if id, ok := n.(*ast.Ident); ok && pass.TypesInfo.Uses[id] == errVar {
				used = true
				break
			}
		}
		if !used {
			pass.Reportf(stmt.Pos(), "handle %s in its own branch first, then check the other condition", errVar.Name())
		}
	}
	return nil, nil
}
