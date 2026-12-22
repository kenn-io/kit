// Package bubble detects AST nodes running inside a testing/synctest bubble.
package bubble

import (
	"go/ast"
	"go/types"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/ast/inspector"

	"go.kenn.io/kit/lint/internal/astutil"
)

// Checker reports whether a node lies inside a synctest bubble: a literal
// passed inline to synctest.Test (or synctest.Run), or the declaration or
// literal behind an identifier passed by name when every use of it is through
// synctest.Test or synctest.Run.
func Checker(pass *analysis.Pass, inspect *inspector.Inspector) func(ast.Node) bool {
	var bubbles []ast.Node
	callbackUses := map[types.Object]int{}
	for file := range inspect.Root().Children() {
		// A call resolves to synctest only in a file that imports it.
		if !astutil.Imports(file.Node().(*ast.File), "testing/synctest") {
			continue
		}
		for c := range file.Preorder((*ast.CallExpr)(nil)) {
			call := c.Node().(*ast.CallExpr)
			if !astutil.IsPackageFunc(pass, call, "testing/synctest", "Test", "Run") {
				continue
			}
			for _, arg := range call.Args {
				switch arg := ast.Unparen(arg).(type) {
				case *ast.FuncLit:
					bubbles = append(bubbles, arg)
				case *ast.Ident:
					if obj := pass.TypesInfo.Uses[arg]; obj != nil {
						if _, ok := obj.Type().Underlying().(*types.Signature); ok {
							callbackUses[obj]++
						}
					}
				}
			}
		}
	}
	if len(callbackUses) > 0 {
		uses := map[types.Object]int{}
		for _, obj := range pass.TypesInfo.Uses {
			if callbackUses[obj] > 0 {
				uses[obj]++
			}
		}
		bodies := functionBodies(pass)
		for obj, count := range callbackUses {
			if body := bodies[obj]; body != nil && count == uses[obj] {
				bubbles = append(bubbles, body)
			}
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
