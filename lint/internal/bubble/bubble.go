// Package bubble detects AST nodes running inside a testing/synctest bubble.
package bubble

import (
	"go/ast"
	"go/types"
	"slices"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"
)

// Checker reports whether a node lies inside a synctest bubble: a literal
// passed inline to synctest.Test (or synctest.Run), or the declaration or
// literal behind an identifier passed by name when every use of it is through
// synctest.Test or synctest.Run.
func Checker(pass *analysis.Pass, inspect *inspector.Inspector) func(ast.Node) bool {
	bodies := functionBodies(pass)
	var bubbles []ast.Node
	uses := make(map[types.Object]int, len(bodies))
	for _, obj := range pass.TypesInfo.Uses {
		if _, ok := bodies[obj]; ok {
			uses[obj]++
		}
	}
	callbackUses := make(map[types.Object]int, len(bodies))
	inspect.Preorder([]ast.Node{(*ast.CallExpr)(nil)}, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		if !isPackageFunc(pass, call, "testing/synctest", "Test", "Run") {
			return
		}
		for _, arg := range call.Args {
			switch arg := ast.Unparen(arg).(type) {
			case *ast.FuncLit:
				bubbles = append(bubbles, arg)
			case *ast.Ident:
				if obj := pass.TypesInfo.Uses[arg]; bodies[obj] != nil {
					callbackUses[obj]++
				}
			}
		}
	})
	for obj, count := range callbackUses {
		if count == uses[obj] {
			bubbles = append(bubbles, bodies[obj])
		}
	}
	return func(n ast.Node) bool {
		for _, b := range bubbles {
			if n.Pos() >= b.Pos() && n.End() <= b.End() {
				return true
			}
		}
		return false
	}
}

// functionBodies maps each function declared in the package, and each variable
// initialized with a function literal, to the node holding its body.
func functionBodies(pass *analysis.Pass) map[types.Object]ast.Node {
	bodies := map[types.Object]ast.Node{}
	bind := func(name *ast.Ident, value ast.Expr) {
		if lit, ok := ast.Unparen(value).(*ast.FuncLit); ok {
			if obj := pass.TypesInfo.Defs[name]; obj != nil {
				bodies[obj] = lit
			}
		}
	}
	for _, file := range pass.Files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if obj := pass.TypesInfo.Defs[n.Name]; obj != nil && n.Body != nil {
					bodies[obj] = n.Body
				}
			case *ast.AssignStmt:
				if len(n.Lhs) == len(n.Rhs) {
					for i, lhs := range n.Lhs {
						if name, ok := lhs.(*ast.Ident); ok {
							bind(name, n.Rhs[i])
						}
					}
				}
			case *ast.ValueSpec:
				if len(n.Names) == len(n.Values) {
					for i, name := range n.Names {
						bind(name, n.Values[i])
					}
				}
			}
			return true
		})
	}
	return bodies
}

func isPackageFunc(pass *analysis.Pass, call *ast.CallExpr, pkgPath string, names ...string) bool {
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != pkgPath {
		return false
	}
	return slices.Contains(names, fn.Name())
}
