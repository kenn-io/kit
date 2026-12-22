// Package calltarget resolves calls through a local function or method value
// when every use of the initialized variable is a direct call.
package calltarget

import (
	"go/ast"
	"go/types"
	"reflect"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/edge"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
)

// Resolver maps local call-only variables to their original callable expression.
type Resolver map[types.Object]ast.Expr

// Analyzer builds the package's Resolver once for every analyzer that needs it.
var Analyzer = &analysis.Analyzer{
	Name:       "calltargets",
	Doc:        "indexes local function values whose every use is a direct call",
	Requires:   []*analysis.Analyzer{inspect.Analyzer},
	ResultType: reflect.TypeFor[Resolver](),
	Run: func(pass *analysis.Pass) (any, error) {
		return index(pass.ResultOf[inspect.Analyzer].(*inspector.Inspector).Root(), pass.TypesInfo), nil
	},
}

// Of returns the package's Resolver. The analyzer must require Analyzer.
func Of(pass *analysis.Pass) Resolver { return pass.ResultOf[Analyzer].(Resolver) }

// index records function values initialized by declarations and short assignments.
func index(root inspector.Cursor, info *types.Info) Resolver {
	bindings := Resolver{}
	bind := func(name ast.Expr, value ast.Expr) {
		id, ok := name.(*ast.Ident)
		if !ok {
			return
		}
		v, ok := info.Defs[id].(*types.Var)
		if !ok || v.Parent() == v.Pkg().Scope() {
			return
		}
		if _, ok := v.Type().Underlying().(*types.Signature); ok {
			bindings[v] = value
		}
	}
	for c := range root.Preorder((*ast.AssignStmt)(nil), (*ast.ValueSpec)(nil)) {
		switch n := c.Node().(type) {
		case *ast.AssignStmt:
			if len(n.Lhs) == len(n.Rhs) {
				for i, lhs := range n.Lhs {
					bind(lhs, n.Rhs[i])
				}
			}
		case *ast.ValueSpec:
			if len(n.Names) == len(n.Values) {
				for i, id := range n.Names {
					bind(id, n.Values[i])
				}
			}
		}
	}
	if len(bindings) != 0 {
		// Comparing names first avoids resolving almost every identifier.
		names := make(map[string]bool, len(bindings))
		for obj := range bindings {
			names[obj.Name()] = true
		}
		for c := range root.Preorder((*ast.Ident)(nil)) {
			id := c.Node().(*ast.Ident)
			if !names[id.Name] {
				continue
			}
			obj := info.Uses[id]
			if bindings[obj] != nil && c.UnparenEnclosing().ParentEdgeKind() != edge.CallExpr_Fun {
				delete(bindings, obj)
			}
		}
	}
	return bindings
}

// Func returns the declared function behind a call, including bound method values.
func (r Resolver) Func(info *types.Info, call *ast.CallExpr) *types.Func {
	obj := typeutil.Callee(info, call)
	if value := r[obj]; value != nil {
		obj = typeutil.Callee(info, &ast.CallExpr{Fun: value})
	}
	fn, _ := obj.(*types.Func)
	return fn
}
