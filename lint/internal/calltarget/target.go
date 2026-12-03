// Package calltarget resolves calls through a local function or method value
// when every use of the initialized variable is a direct call.
package calltarget

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/ast/edge"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
)

// Resolver maps local call-only variables to their original callable expression.
type Resolver map[types.Object]ast.Expr

// New indexes function values initialized by declarations and short assignments.
func New(root inspector.Cursor, info *types.Info) Resolver {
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
		for c := range root.Preorder((*ast.Ident)(nil)) {
			obj := info.Uses[c.Node().(*ast.Ident)]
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
