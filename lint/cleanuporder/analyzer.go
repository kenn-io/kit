// Package cleanuporder reports resource releases registered too late for test components.
// Review workers started directly in the test body by hand; the AGENTS.md rule still covers them.
package cleanuporder

import (
	"go/ast"
	"go/token"
	"go/types"

	"go.kenn.io/kit/lint/internal/astutil"
	"go.kenn.io/kit/lint/internal/calltarget"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
)

// Analyzer detects recognized cleanup ordering mistakes in tests.
var Analyzer = &analysis.Analyzer{Name: "cleanuporder", Doc: "reports resources released before test components stop", Requires: []*analysis.Analyzer{inspect.Analyzer}, Run: run}

func run(pass *analysis.Pass) (any, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	root := insp.Root()
	resolver := calltarget.New(root, pass.TypesInfo)
	helpers := map[*types.Func]helper{}
	for c := range root.Preorder((*ast.FuncDecl)(nil)) {
		fn := c.Node().(*ast.FuncDecl)
		if fn.Body == nil {
			continue
		}
		obj, _ := pass.TypesInfo.Defs[fn.Name].(*types.Func)
		indexes := map[int]bool{}
		idx := 0
		for _, field := range fn.Type.Params.List {
			for _, name := range field.Names {
				target := pass.TypesInfo.Defs[name]
				if registersCleanup(pass, fn.Body, target) {
					indexes[idx] = true
				}
				idx++
			}
		}
		if obj != nil && len(indexes) > 0 {
			helpers[obj] = helper{tests: indexes}
		}
	}
	for c := range root.Preorder((*ast.FuncDecl)(nil), (*ast.FuncLit)(nil)) {
		var typ *ast.FuncType
		var body *ast.BlockStmt
		switch n := c.Node().(type) {
		case *ast.FuncDecl:
			typ, body = n.Type, n.Body
		case *ast.FuncLit:
			typ, body = n.Type, n.Body
		}
		if body == nil || typ == nil || typ.Params == nil || !astutil.IsTestFile(pass, body) {
			continue
		}
		tests := map[types.Object]bool{}
		for _, f := range typ.Params.List {
			for _, n := range f.Names {
				o := pass.TypesInfo.Defs[n]
				if o != nil && astutil.IsTestingType(o.Type(), "T", "TB") {
					tests[o] = true
				}
			}
		}
		if len(tests) == 1 {
			check(pass, resolver, helpers, tests, body)
		}
	}
	return nil, nil
}

type helper struct {
	tests map[int]bool
}

type component struct {
	pos     token.Pos
	objects map[types.Object]bool
}
type release struct {
	pos      token.Pos
	object   types.Object
	deferred bool
}

func check(pass *analysis.Pass, resolver calltarget.Resolver, helpers map[*types.Func]helper, tests map[types.Object]bool, body *ast.BlockStmt) {
	var components []component
	var releases []release
	for _, stmt := range body.List {
		if d, ok := stmt.(*ast.DeferStmt); ok {
			if lit, ok := ast.Unparen(d.Call.Fun).(*ast.FuncLit); ok {
				for _, obj := range cleanupReleases(pass, lit) {
					releases = append(releases, release{pos: d.Pos(), object: obj, deferred: true})
				}
			} else if obj := released(pass, d.Call); obj != nil {
				releases = append(releases, release{pos: d.Pos(), object: obj, deferred: true})
			}
		}
		for _, call := range statementCalls(stmt) {
			if c := startedComponent(pass, resolver, helpers, tests, call); c != nil {
				components = append(components, *c)
			}
			releases = append(releases, callReleases(pass, tests, call)...)
		}
	}
	reportReleases(pass, components, releases)
}

// callReleases returns the releases a top-level call performs directly or registers with t.Cleanup.
func callReleases(pass *analysis.Pass, tests map[types.Object]bool, call *ast.CallExpr) []release {
	if !astutil.IsTestingMethod(pass, call, "Cleanup") {
		return nil
	}
	recv := astutil.MethodReceiver(pass, call)
	if !tests[astutil.IdentObject(pass, recv)] || len(call.Args) != 1 {
		return nil
	}
	var out []release
	for _, obj := range cleanupReleases(pass, call.Args[0]) {
		out = append(out, release{pos: call.Pos(), object: obj})
	}
	return out
}

// reportReleases warns about releases that run before the component they feed stops.
func reportReleases(pass *analysis.Pass, components []component, releases []release) {
	for _, r := range releases {
		for _, c := range components {
			if !c.objects[r.object] {
				continue
			}
			if r.deferred {
				pass.Reportf(r.pos, "register resource release with t.Cleanup before calling the helper")
			} else if r.pos > c.pos {
				pass.Reportf(r.pos, "register resource cleanup before starting the component")
			} else {
				continue
			}
			break
		}
	}
}

// startedComponent describes the component a helper call starts, if the call
// hands one of the tests to a helper that registers cleanup on it.
func startedComponent(pass *analysis.Pass, resolver calltarget.Resolver, helpers map[*types.Func]helper, tests map[types.Object]bool, call *ast.CallExpr) *component {
	h := helpers[resolver.Func(pass.TypesInfo, call)]
	args := call.Args
	matches := false
	for i := range h.tests {
		if i < len(args) && tests[astutil.IdentObject(pass, args[i])] {
			matches = true
		}
	}
	if !matches {
		return nil
	}
	c := &component{pos: call.End(), objects: map[types.Object]bool{}}
	for _, arg := range args {
		if obj := resourceObject(pass, arg); obj != nil {
			c.objects[obj] = true
		}
	}
	return c
}

// registersCleanup reports a top-level t.Cleanup on target.
func registersCleanup(pass *analysis.Pass, body *ast.BlockStmt, target types.Object) bool {
	if target == nil {
		return false
	}
	for _, stmt := range body.List {
		expr, ok := stmt.(*ast.ExprStmt)
		if !ok {
			continue
		}
		call, ok := expr.X.(*ast.CallExpr)
		if ok && astutil.IsTestingMethod(pass, call, "Cleanup") {
			recv := astutil.MethodReceiver(pass, call)
			if astutil.IdentObject(pass, recv) == target {
				return true
			}
		}
	}
	return false
}

// statementCalls returns top-level calls in expression and assignment statements.
func statementCalls(stmt ast.Stmt) []*ast.CallExpr {
	switch stmt.(type) {
	case *ast.ExprStmt, *ast.AssignStmt:
	default:
		return nil
	}
	var calls []*ast.CallExpr
	ast.Inspect(stmt, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok {
			calls = append(calls, call)
		}
		return true
	})
	return calls
}

func released(pass *analysis.Pass, call *ast.CallExpr) types.Object {
	if astutil.IsPackageFunc(pass, call, "os", "RemoveAll") && len(call.Args) == 1 {
		return astutil.IdentObject(pass, call.Args[0])
	}
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Close" || len(call.Args) != 0 || pass.TypesInfo.Selections[sel] == nil {
		return nil
	}
	return astutil.IdentObject(pass, sel.X)
}

func resourceObject(pass *analysis.Pass, expr ast.Expr) types.Object {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if ok && len(call.Args) > 0 && (astutil.IsPackageFunc(pass, call, "path/filepath", "Join") || astutil.IsPackageFunc(pass, call, "path", "Join")) {
		return resourceObject(pass, call.Args[0])
	}
	return astutil.IdentObject(pass, expr)
}

func cleanupReleases(pass *analysis.Pass, expr ast.Expr) []types.Object {
	var objects []types.Object
	seen := map[types.Object]bool{}
	add := func(obj types.Object) {
		if obj != nil && !seen[obj] {
			seen[obj] = true
			objects = append(objects, obj)
		}
	}
	if sel, ok := ast.Unparen(expr).(*ast.SelectorExpr); ok {
		if selection := pass.TypesInfo.Selections[sel]; selection != nil && selection.Kind() == types.MethodVal && sel.Sel.Name == "Close" {
			add(astutil.IdentObject(pass, sel.X))
		}
	} else {
		ast.Inspect(expr, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				add(released(pass, call))
			}
			return true
		})
	}
	return objects
}
