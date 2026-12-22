// Package bubble detects AST nodes running inside a testing/synctest bubble.
package bubble

import (
	"go/ast"
	"go/types"
	"reflect"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"

	"go.kenn.io/kit/lint/internal/astutil"
)

// Analyzer finds the package's synctest bubbles once for every analyzer that
// needs them. Its result is a Set.
var Analyzer = &analysis.Analyzer{
	Name:       "synctestbubbles",
	Doc:        "finds the functions that run inside a testing/synctest bubble",
	Requires:   []*analysis.Analyzer{inspect.Analyzer},
	ResultType: reflect.TypeFor[Set](),
	Run:        run,
}

// Set holds the bubbles of a package: each literal passed inline to
// synctest.Test (or synctest.Run), and the declaration or literal behind an
// identifier passed by name when every use of it is through synctest.Test or
// synctest.Run.
type Set []ast.Node

// Of returns the bubbles of the package. The analyzer must require Analyzer.
func Of(pass *analysis.Pass) Set { return pass.ResultOf[Analyzer].(Set) }

// Contains reports whether n lies inside a bubble.
func (s Set) Contains(n ast.Node) bool {
	for _, b := range s {
		if n.Pos() >= b.Pos() && n.End() <= b.End() {
			return true
		}
	}
	return false
}

func run(pass *analysis.Pass) (any, error) {
	root := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector).Root()
	var bubbles Set
	callbackUses := map[types.Object]int{}
	for file := range root.Children() {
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
	return bubbles, nil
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
