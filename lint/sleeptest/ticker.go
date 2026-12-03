package sleeptest

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ast/inspector"
)

// Follow local ticker and channel bindings back to the time package. A
// ticker that a test only constructs, stops, or hands off is not a wait.
func checkTickerWaits(pass *analysis.Pass, inspect *inspector.Inspector, check func(ast.Node) bool) {
	type binding struct {
		value ast.Expr
		block ast.Node
	}
	values := map[types.Object][]binding{}
	bind := func(lhs ast.Expr, rhs ast.Expr, block ast.Node) {
		if id, ok := lhs.(*ast.Ident); ok {
			obj := pass.TypesInfo.ObjectOf(id)
			values[obj] = append(values[obj], binding{rhs, block})
		}
	}
	// A select with a default polls without waiting. Its case bodies may
	// still contain blocking receives of their own.
	nonblocking := map[*ast.UnaryExpr]bool{}
	for c := range inspect.Root().Preorder((*ast.AssignStmt)(nil), (*ast.ValueSpec)(nil), (*ast.SelectStmt)(nil)) {
		switch n := c.Node().(type) {
		case *ast.AssignStmt:
			if len(n.Lhs) == len(n.Rhs) {
				for i, lhs := range n.Lhs {
					bind(lhs, n.Rhs[i], c.Parent().Node())
				}
			}
		case *ast.ValueSpec:
			if len(n.Names) == len(n.Values) {
				for i, name := range n.Names {
					bind(name, n.Values[i], c.Parent().Parent().Node())
				}
			}
		case *ast.SelectStmt:
			for _, stmt := range n.Body.List {
				if stmt.(*ast.CommClause).Comm != nil {
					continue
				}
				for _, stmt := range n.Body.List {
					switch comm := stmt.(*ast.CommClause).Comm.(type) {
					case *ast.ExprStmt:
						recv, _ := ast.Unparen(comm.X).(*ast.UnaryExpr)
						nonblocking[recv] = true
					case *ast.AssignStmt:
						recv, _ := ast.Unparen(comm.Rhs[0]).(*ast.UnaryExpr)
						nonblocking[recv] = true
					}
				}
				break
			}
		}
	}
	var origin func(ast.Expr, bool, map[ast.Expr]bool) string
	origin = func(expr ast.Expr, ticker bool, seen map[ast.Expr]bool) string {
		if seen[expr] {
			return ""
		}
		seen[expr] = true
		switch e := ast.Unparen(expr).(type) {
		case *ast.CallExpr:
			if ticker && isPackageFunc(pass, e, "time", "NewTicker") {
				return "time.NewTicker"
			}
			if !ticker && isPackageFunc(pass, e, "time", "Tick") {
				return "time.Tick"
			}
		case *ast.SelectorExpr:
			if !ticker && e.Sel.Name == "C" {
				return origin(e.X, true, seen)
			}
		case *ast.Ident:
			for _, b := range slices.Backward(values[pass.TypesInfo.ObjectOf(e)]) {
				if b.value.Pos() >= e.Pos() {
					continue
				}
				if name := origin(b.value, ticker, seen); name != "" {
					return name
				}
				// An assignment in the same enclosing block replaced any
				// older value by the time control reached this use.
				if b.block.Pos() <= e.Pos() && e.End() <= b.block.End() {
					break
				}
			}
		}
		return ""
	}
	inspect.Preorder([]ast.Node{(*ast.UnaryExpr)(nil), (*ast.RangeStmt)(nil)}, func(n ast.Node) {
		if !check(n) {
			return
		}
		var x ast.Expr
		switch n := n.(type) {
		case *ast.UnaryExpr:
			if n.Op != token.ARROW || nonblocking[n] {
				return
			}
			x = n.X
		case *ast.RangeStmt:
			x = n.X
		}
		if name := origin(x, false, map[ast.Expr]bool{}); name != "" {
			pass.Reportf(n.Pos(), "wait on %s in a test outside a synctest bubble; wait on the event or run inside synctest.Test", name)
		}
	})
}
