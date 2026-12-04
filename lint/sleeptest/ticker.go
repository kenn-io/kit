package sleeptest

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ast/inspector"

	"go.kenn.io/kit/lint/internal/astutil"
)

// Follow direct time.Tick / time.NewTicker expressions and variables
// initialized once (never reassigned or address-taken). A ticker that a test
// only constructs, stops, or hands off is not a wait.
func checkTickerWaits(pass *analysis.Pass, inspect *inspector.Inspector, check func(ast.Node) bool) {
	initExpr := map[*types.Var]ast.Expr{}
	mutated := map[*types.Var]bool{}
	// Writing a Ticker's C field, or taking its address, retargets every
	// alias of that ticker. Tracking which aliases share it needs pointer
	// analysis, so any such write stops ticker fields from being followed.
	tickerFieldWritten := false
	recordInit := func(id *ast.Ident, rhs ast.Expr) {
		v, ok := pass.TypesInfo.Defs[id].(*types.Var)
		if !ok || !isTickerOrChan(v.Type()) {
			return
		}
		initExpr[v] = rhs
	}
	markMutated := func(expr ast.Expr) {
		switch e := ast.Unparen(expr).(type) {
		case *ast.Ident:
			v, ok := pass.TypesInfo.Uses[e].(*types.Var)
			if ok && isTickerOrChan(v.Type()) {
				mutated[v] = true
			}
		case *ast.SelectorExpr:
			if isTickerField(pass, e) {
				tickerFieldWritten = true
			}
		}
	}

	// A select with a default polls without waiting. Its case bodies may
	// still contain blocking receives of their own.
	nonblocking := map[*ast.UnaryExpr]bool{}
	for c := range inspect.Root().Preorder(
		(*ast.AssignStmt)(nil),
		(*ast.ValueSpec)(nil),
		(*ast.UnaryExpr)(nil),
		(*ast.RangeStmt)(nil),
		(*ast.SelectStmt)(nil),
	) {
		switch n := c.Node().(type) {
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				id, ok := ast.Unparen(lhs).(*ast.Ident)
				if !ok {
					markMutated(lhs)
					continue
				}
				if _, isDef := pass.TypesInfo.Defs[id]; isDef {
					if len(n.Lhs) == len(n.Rhs) {
						recordInit(id, n.Rhs[i])
					}
					continue
				}
				markMutated(id)
			}
		case *ast.ValueSpec:
			if len(n.Names) == len(n.Values) {
				for i, name := range n.Names {
					recordInit(name, n.Values[i])
				}
			}
		case *ast.UnaryExpr:
			if n.Op == token.AND {
				markMutated(n.X)
			}
		case *ast.RangeStmt:
			if n.Tok == token.ASSIGN {
				if n.Key != nil {
					markMutated(n.Key)
				}
				if n.Value != nil {
					markMutated(n.Value)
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
						if recv, ok := ast.Unparen(comm.X).(*ast.UnaryExpr); ok && recv.Op == token.ARROW {
							nonblocking[recv] = true
						}
					case *ast.AssignStmt:
						if len(comm.Rhs) == 1 {
							if recv, ok := ast.Unparen(comm.Rhs[0]).(*ast.UnaryExpr); ok && recv.Op == token.ARROW {
								nonblocking[recv] = true
							}
						}
					}
				}
				break
			}
		}
	}

	var origin func(ast.Expr, bool, map[*types.Var]bool) string
	origin = func(expr ast.Expr, ticker bool, seen map[*types.Var]bool) string {
		switch e := ast.Unparen(expr).(type) {
		case *ast.CallExpr:
			if ticker && astutil.IsPackageFunc(pass, e, "time", "NewTicker") {
				return "time.NewTicker"
			}
			if !ticker && astutil.IsPackageFunc(pass, e, "time", "Tick") {
				return "time.Tick"
			}
		case *ast.SelectorExpr:
			if !ticker && e.Sel.Name == "C" && !tickerFieldWritten {
				return origin(e.X, true, seen)
			}
		case *ast.Ident:
			v, ok := pass.TypesInfo.Uses[e].(*types.Var)
			if !ok || mutated[v] || seen[v] {
				return ""
			}
			rhs := initExpr[v]
			if rhs == nil {
				return ""
			}
			if seen == nil {
				seen = map[*types.Var]bool{}
			}
			seen[v] = true
			return origin(rhs, ticker, seen)
		}
		return ""
	}

	inspect.Preorder([]ast.Node{(*ast.UnaryExpr)(nil), (*ast.RangeStmt)(nil)}, func(n ast.Node) {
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
		if !isTimeChan(pass.TypesInfo.TypeOf(x)) || !check(n) {
			return
		}
		if name := origin(x, false, nil); name != "" {
			pass.Reportf(n.Pos(), "wait on %s in a test outside a synctest bubble; wait on the event or run inside synctest.Test", name)
		}
	})
}

// isTickerField reports whether sel selects the C field that package time
// declares, however it is reached: through a pointer or value, an explicit
// dereference, or an embedding struct. Ticker and Timer both declare C, and
// treating a Timer write the same way only drops reports.
func isTickerField(pass *analysis.Pass, sel *ast.SelectorExpr) bool {
	selection, ok := pass.TypesInfo.Selections[sel]
	if !ok || selection.Kind() != types.FieldVal {
		return false
	}
	field, ok := selection.Obj().(*types.Var)
	return ok && field.IsField() && field.Name() == "C" && field.Pkg() != nil && field.Pkg().Path() == "time"
}

func isTickerOrChan(typ types.Type) bool {
	return isTimeTicker(typ) || isTimeChan(typ)
}

func isTimeTicker(typ types.Type) bool {
	if typ == nil {
		return false
	}
	ptr, ok := typ.Underlying().(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "time" && named.Obj().Name() == "Ticker"
}

func isTimeChan(typ types.Type) bool {
	if typ == nil {
		return false
	}
	ch, ok := typ.Underlying().(*types.Chan)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ch.Elem()).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "time" && named.Obj().Name() == "Time"
}
