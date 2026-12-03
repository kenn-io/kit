// Package literaltimeout reports time budgets chosen inline in production code.
//
// mnd reports the literal in `5*time.Second` too, but for every number in
// the repository, and it cannot be limited to deadlines. This check covers
// only context deadlines and HTTP client timeouts, and it also reports a
// bare time unit such as time.Second.
//
// A budget built only from the program's own named constants, such as
// `total - pause`, `time.Duration(requestBudget)`, or `retries*time.Second`,
// already names its policy and is accepted. Zero is accepted too: it disables an HTTP client
// timeout and is not a budget.
//
// A deadline stored in a variable before context.WithDeadline is not
// followed. Reporting every time.Now().Add(constant) instead would also
// report cache lifetimes and cookie expiry, which are not deadlines.
package literaltimeout

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"

	"go.kenn.io/kit/lint/internal/calltarget"
)

// Analyzer checks inline timeouts without exempting any packages or functions.
var Analyzer = New(nil)

// New exempts exact import paths and fully qualified function names.
func New(allow []string) *analysis.Analyzer {
	a := &analysis.Analyzer{
		Name:     "literaltimeout",
		Doc:      "reports inline constant budgets for context deadlines and HTTP clients outside tests",
		Requires: []*analysis.Analyzer{inspect.Analyzer},
		Run: func(pass *analysis.Pass) (any, error) {
			if !slices.Contains(allow, pass.Pkg.Path()) {
				check(pass, allow)
			}
			return nil, nil
		},
	}
	a.Flags.Func("allow", "exempt this package or function (repeatable)", func(name string) error {
		allow = append(allow, name)
		return nil
	})
	return a
}

func check(pass *analysis.Pass, allow []string) {
	root := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector).Root()
	info := pass.TypesInfo
	targets := calltarget.New(root, info)
	report := func(c inspector.Cursor, budget ast.Expr) {
		if budget == nil || !inlineConstant(info, budget) || strings.HasSuffix(pass.Fset.PositionFor(budget.Pos(), false).Filename, "_test.go") {
			return
		}
		for fn := range c.Enclosing((*ast.FuncDecl)(nil)) {
			if obj, ok := info.Defs[fn.Node().(*ast.FuncDecl).Name].(*types.Func); ok && slices.Contains(allow, obj.FullName()) {
				return
			}
			break
		}
		pass.Reportf(budget.Pos(), "take the timeout from configuration or a named, documented policy value")
	}
	for c := range root.Preorder((*ast.CallExpr)(nil), (*ast.CompositeLit)(nil), (*ast.AssignStmt)(nil)) {
		switch n := c.Node().(type) {
		case *ast.CallExpr:
			report(c, contextBudget(info, targets, n))
		case *ast.CompositeLit:
			report(c, clientBudget(info, n))
		case *ast.AssignStmt:
			if len(n.Lhs) != len(n.Rhs) {
				continue
			}
			for i, lhs := range n.Lhs {
				if isClientTimeout(info, lhs) {
					report(c, n.Rhs[i])
				}
			}
		}
	}
}

func contextBudget(info *types.Info, targets calltarget.Resolver, call *ast.CallExpr) ast.Expr {
	fn := targets.Func(info, call)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != "context" || len(call.Args) < 2 {
		return nil
	}
	switch fn.Name() {
	case "WithTimeout", "WithTimeoutCause":
		return call.Args[1]
	case "WithDeadline", "WithDeadlineCause":
		add, ok := ast.Unparen(call.Args[1]).(*ast.CallExpr)
		if !ok || len(add.Args) == 0 {
			return nil
		}
		target := targets.Func(info, add)
		if target == nil || target.FullName() != "(time.Time).Add" {
			return nil
		}
		method := add.Fun
		if bound := targets[typeutil.Callee(info, add)]; bound != nil {
			method = bound
		}
		sel, ok := ast.Unparen(method).(*ast.SelectorExpr)
		if !ok {
			return nil
		}
		base := sel.X
		if len(add.Args) == 2 { // time.Time.Add(now, duration)
			base = add.Args[0]
		}
		now, ok := ast.Unparen(base).(*ast.CallExpr)
		if ok {
			if f := targets.Func(info, now); f != nil && f.FullName() == "time.Now" {
				return add.Args[len(add.Args)-1]
			}
		}
	}
	return nil
}

func clientBudget(info *types.Info, lit *ast.CompositeLit) ast.Expr {
	typ := types.Unalias(info.TypeOf(lit))
	if ptr, ok := typ.(*types.Pointer); ok {
		typ = types.Unalias(ptr.Elem())
	}
	named, ok := typ.(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "net/http" || named.Obj().Name() != "Client" {
		return nil
	}
	fields := named.Underlying().(*types.Struct)
	for i, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if kv.Key.(*ast.Ident).Name == "Timeout" {
				return kv.Value
			}
		} else if fields.Field(i).Name() == "Timeout" {
			return elt
		}
	}
	return nil
}

// isClientTimeout reports whether expr selects http.Client's Timeout field,
// directly or through a struct that embeds the client.
func isClientTimeout(info *types.Info, expr ast.Expr) bool {
	sel, ok := ast.Unparen(expr).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Timeout" {
		return false
	}
	field, ok := info.Uses[sel.Sel].(*types.Var)
	if !ok || !field.IsField() || field.Pkg() == nil || field.Pkg().Path() != "net/http" {
		return false
	}
	client, ok := field.Pkg().Scope().Lookup("Client").(*types.TypeName)
	if !ok {
		return false
	}
	fields, ok := client.Type().Underlying().(*types.Struct)
	return ok && slices.Contains(slices.Collect(fields.Fields()), field)
}

func inlineConstant(info *types.Info, expr ast.Expr) bool {
	value := info.Types[expr].Value
	return value != nil && constant.Sign(value) != 0 && spellsValue(info, expr)
}

// spellsValue reports whether a constant expression writes a number or a
// standard time unit at the use site. time.Second and the other units only
// name a unit of measure; an application constant names the policy.
func spellsValue(info *types.Info, expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident, *ast.SelectorExpr:
		return isUnit(info, e)
	case *ast.UnaryExpr:
		return spellsValue(info, e.X)
	case *ast.BinaryExpr:
		// A named count of units, such as retries*time.Second, is named.
		if e.Op == token.MUL {
			if isUnit(info, e.X) {
				return spellsValue(info, e.Y)
			}
			if isUnit(info, e.Y) {
				return spellsValue(info, e.X)
			}
		}
		return spellsValue(info, e.X) || spellsValue(info, e.Y)
	case *ast.CallExpr:
		// A conversion or a constant builtin such as min.
		return len(e.Args) == 0 || slices.ContainsFunc(e.Args, func(arg ast.Expr) bool { return spellsValue(info, arg) })
	}
	return true
}

// isUnit reports whether expr is a standard time unit, possibly converted
// to another numeric type as in float64(time.Second).
func isUnit(info *types.Info, expr ast.Expr) bool {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return fromTime(info.Uses[e])
	case *ast.SelectorExpr:
		return fromTime(info.Uses[e.Sel])
	case *ast.CallExpr:
		return len(e.Args) == 1 && info.Types[e.Fun].IsType() && isUnit(info, e.Args[0])
	}
	return false
}

func fromTime(obj types.Object) bool {
	return obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "time"
}
