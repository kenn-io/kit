// Package errbranch recognizes error guards and exits shared by the error analyzers.
package errbranch

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/ast/inspector"
)

// CheckedError returns the variable in a comparison of an error against nil.
func CheckedError(info *types.Info, expr ast.Expr) *types.Var {
	id, ok := NonNilError(info, expr).(*ast.Ident)
	if !ok {
		return nil
	}
	v, _ := info.Uses[id].(*types.Var)
	return v
}

// NonNilError returns the error operand of a comparison against nil.
func NonNilError(info *types.Info, expr ast.Expr) ast.Expr {
	cmp, ok := ast.Unparen(expr).(*ast.BinaryExpr)
	if !ok || cmp.Op != token.NEQ {
		return nil
	}
	value := cmp.X
	if info.Types[cmp.X].IsNil() {
		value = cmp.Y
	} else if !info.Types[cmp.Y].IsNil() {
		return nil
	}
	if !types.Implements(info.TypeOf(value), types.Universe.Lookup("error").Type().Underlying().(*types.Interface)) {
		return nil
	}
	return ast.Unparen(value)
}

// DropsOnExit checks for a final return or continue. An enclosing caller can
// still read a captured error, and a bare return preserves named results.
func DropsOnExit(branch inspector.Cursor, checked *types.Var) bool {
	body := branch.Node().(*ast.IfStmt).Body.List
	if len(body) == 0 {
		return false
	}
	for fn := range branch.Enclosing((*ast.FuncDecl)(nil), (*ast.FuncLit)(nil)) {
		if checked.Pos() < fn.Node().Pos() || checked.Pos() >= fn.Node().End() {
			return false
		}
		break
	}
	switch exit := body[len(body)-1].(type) {
	case *ast.BranchStmt:
		return exit.Tok == token.CONTINUE
	case *ast.ReturnStmt:
		return len(exit.Results) > 0 || checked.Kind() != types.ResultVar
	}
	return false
}
