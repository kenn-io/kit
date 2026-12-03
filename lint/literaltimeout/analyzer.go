// Package literaltimeout reports time budgets chosen inline in production code.
package literaltimeout

import (
	"go/ast"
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
	for c := range root.Preorder((*ast.CallExpr)(nil), (*ast.CompositeLit)(nil)) {
		var budget ast.Expr
		switch n := c.Node().(type) {
		case *ast.CallExpr:
			budget = contextBudget(info, targets, n)
		case *ast.CompositeLit:
			budget = clientBudget(info, n)
		}
		if budget == nil || !inlineConstant(info, budget) || strings.HasSuffix(pass.Fset.PositionFor(c.Node().Pos(), false).Filename, "_test.go") {
			continue
		}
		permitted := false
		for fn := range c.Enclosing((*ast.FuncDecl)(nil)) {
			obj := info.Defs[fn.Node().(*ast.FuncDecl).Name].(*types.Func)
			permitted = slices.Contains(allow, obj.FullName())
			break
		}
		if !permitted {
			pass.Reportf(budget.Pos(), "take the timeout from configuration or a named, documented policy value")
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

func inlineConstant(info *types.Info, expr ast.Expr) bool {
	if info.Types[expr].Value == nil {
		return false
	}
	// A bare application constant already names the policy. time.Second and
	// the other standard units only name a unit of measure.
	var id *ast.Ident
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		id = e
	case *ast.SelectorExpr:
		id = e.Sel
	default:
		return true
	}
	obj := info.Uses[id]
	return obj != nil && obj.Pkg() != nil && obj.Pkg().Path() == "time"
}
