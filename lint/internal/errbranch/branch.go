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
	id, ok := ast.Unparen(value).(*ast.Ident)
	if !ok {
		return nil
	}
	v, ok := info.Uses[id].(*types.Var)
	if !ok || !types.Implements(v.Type(), types.Universe.Lookup("error").Type().Underlying().(*types.Interface)) {
		return nil
	}
	return v
}

// DropsOnExit checks for a final return or continue. A bare return uses its
// enclosing function's named results implicitly.
func DropsOnExit(info *types.Info, branch inspector.Cursor, checked *types.Var) bool {
	body := branch.Node().(*ast.IfStmt).Body.List
	if len(body) == 0 {
		return false
	}
	switch exit := body[len(body)-1].(type) {
	case *ast.BranchStmt:
		return exit.Tok == token.CONTINUE
	case *ast.ReturnStmt:
		if len(exit.Results) == 0 {
			for fn := range branch.Enclosing((*ast.FuncDecl)(nil), (*ast.FuncLit)(nil)) {
				var typ *ast.FuncType
				switch n := fn.Node().(type) {
				case *ast.FuncDecl:
					typ = n.Type
				case *ast.FuncLit:
					typ = n.Type
				}
				if typ.Results != nil {
					for _, field := range typ.Results.List {
						for _, name := range field.Names {
							if info.Defs[name] == checked {
								return false
							}
						}
					}
				}
				break
			}
		}
		return true
	}
	return false
}
