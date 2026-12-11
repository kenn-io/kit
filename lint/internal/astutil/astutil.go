// Package astutil provides shared AST and go/types helpers for kit lint analyzers.
package astutil

import (
	"go/ast"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/typeutil"
)

// TestifyPollingFuncs lists testify polling assertions checked by kit analyzers.
var TestifyPollingFuncs = []string{
	"Eventually", "Eventuallyf",
	"EventuallyWithT", "EventuallyWithTf",
	"Never", "Neverf",
}

// IsPackageFunc reports whether call statically resolves to one of names in pkgPath.
func IsPackageFunc(pass *analysis.Pass, call *ast.CallExpr, pkgPath string, names ...string) bool {
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != pkgPath {
		return false
	}
	return slices.Contains(names, fn.Name())
}

// IsTestifyFunc reports whether call statically resolves to one of names in
// github.com/stretchr/testify/assert or github.com/stretchr/testify/require.
func IsTestifyFunc(pass *analysis.Pass, call *ast.CallExpr, names ...string) bool {
	for _, path := range []string{"github.com/stretchr/testify/assert", "github.com/stretchr/testify/require"} {
		if IsPackageFunc(pass, call, path, names...) {
			return true
		}
	}
	return false
}

// CalleeName returns "<pkg>.<name>" for a statically resolved call.
func CalleeName(pass *analysis.Pass, call *ast.CallExpr) string {
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	return fn.Pkg().Name() + "." + fn.Name()
}

// IsPackageVar reports whether obj is declared at package scope.
func IsPackageVar(obj types.Object) bool {
	return obj != nil && obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope()
}

// IsTestFile reports whether n sits in a *_test.go file.
func IsTestFile(pass *analysis.Pass, n ast.Node) bool {
	return strings.HasSuffix(pass.Fset.Position(n.Pos()).Filename, "_test.go")
}

// ArgAt returns call.Args[i], or nil when i is out of range.
func ArgAt(call *ast.CallExpr, i int) ast.Expr {
	if i < 0 || i >= len(call.Args) {
		return nil
	}
	return call.Args[i]
}

// TestingCallReceiver returns the receiver and argument offset for a method call.
func TestingCallReceiver(pass *analysis.Pass, call *ast.CallExpr) (recv ast.Expr, argOffset int) {
	if recv := MethodReceiver(pass, call); recv != nil {
		return recv, 0
	}
	if len(call.Args) > 0 {
		return call.Args[0], 1
	}
	return nil, 0
}

// IsTestingMethod reports whether a call invokes a named testing method.
func IsTestingMethod(pass *analysis.Pass, call *ast.CallExpr, names ...string) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	selection := pass.TypesInfo.Selections[sel]
	if selection == nil {
		return false
	}
	m, ok := selection.Obj().(*types.Func)
	return ok && m.Pkg() != nil && m.Pkg().Path() == "testing" && slices.Contains(names, m.Name())
}

// MethodReceiver returns the receiver of a method value call.
func MethodReceiver(pass *analysis.Pass, call *ast.CallExpr) ast.Expr {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	if tv, ok := pass.TypesInfo.Types[sel.X]; ok && tv.IsType() {
		return nil
	}
	return sel.X
}
