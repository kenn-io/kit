// Package cleanuporder reports resources released before helper-started test components stop.
// Resource arguments are not traced through fields, aliases, or joined-path variables.
// For filepath.Join and path.Join, only the first operand is treated as the released resource, so Join("", dir) is not followed.
// A variable reassigned between a release and a helper call is treated as one resource; use a separate variable for the second.
// Goroutines started directly in tests are outside its scope. Helpers must
// register cleanup directly; wrappers that delegate are not followed.
// A defer or t.Cleanup closure that stops or waits for the component before releasing the resource still warns.
// A helper using one result from a multi-result call can cause a false warning for another argument.
package cleanuporder

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"slices"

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
		used := backgroundObjects(pass, fn.Body)
		arguments := map[int]bool{}
		idx := 0
		for _, field := range fn.Type.Params.List {
			for _, name := range field.Names {
				target := pass.TypesInfo.Defs[name]
				if target != nil && used[target] {
					arguments[idx] = true
				}
				if registersCleanup(pass, fn.Body, target) {
					indexes[idx] = true
				}
				idx++
			}
		}
		if obj != nil && len(indexes) > 0 {
			helpers[obj] = helper{tests: indexes, used: arguments, params: idx, variadic: obj.Type().(*types.Signature).Variadic()}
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
	tests, used map[int]bool
	params      int
	variadic    bool
}

type component struct {
	pos     token.Pos
	objects map[types.Object]bool
}
type release struct {
	pos      token.Pos
	object   types.Object
	deferred bool // otherwise registered with t.Cleanup, which runs after the helper's cleanup when registered first
}

func check(pass *analysis.Pass, resolver calltarget.Resolver, helpers map[*types.Func]helper, tests map[types.Object]bool, body *ast.BlockStmt) {
	var components []component
	var releases []release
	for _, stmt := range body.List {
		if d, ok := stmt.(*ast.DeferStmt); ok {
			if lit, ok := d.Call.Fun.(*ast.FuncLit); ok {
				for _, obj := range cleanupReleases(pass, lit) {
					releases = append(releases, release{pos: d.Pos(), object: obj, deferred: true})
				}
			} else if obj := released(pass, d.Call); obj != nil {
				releases = append(releases, release{pos: d.Pos(), object: obj, deferred: true})
			}
		}
		for _, call := range statementCalls(pass, stmt) {
			if c := startedComponent(pass, resolver, helpers, tests, call); c != nil {
				components = append(components, *c)
			}
			if astutil.IsTestingMethod(pass, call, "Cleanup") {
				recv, offset := astutil.TestingCallReceiver(pass, call)
				if tests[astutil.IdentObject(pass, recv)] && len(call.Args) == offset+1 {
					for _, obj := range cleanupReleases(pass, call.Args[offset]) {
						releases = append(releases, release{pos: call.Pos(), object: obj})
					}
				}
			}
		}
	}
	reportReleases(pass, components, releases)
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
	if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
		if selection := pass.TypesInfo.Selections[sel]; selection != nil && selection.Kind() == types.MethodExpr && len(args) > 0 {
			args = args[1:]
		}
	}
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
	for i, arg := range args {
		if h.variadic && i >= h.params {
			i = h.params - 1
		}
		if h.used[i] {
			if obj := resourceObject(pass, arg); obj != nil {
				c.objects[obj] = true
			}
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
			recv, _ := astutil.TestingCallReceiver(pass, call)
			if astutil.IdentObject(pass, recv) == target {
				return true
			}
		}
	}
	return false
}

// statementCalls returns calls in top-level statement expressions, excluding function bodies.
func statementCalls(pass *analysis.Pass, stmt ast.Stmt) []*ast.CallExpr {
	var exprs []ast.Expr
	switch x := stmt.(type) {
	case *ast.ExprStmt:
		exprs = []ast.Expr{x.X}
	case *ast.AssignStmt:
		exprs = x.Rhs
	case *ast.DeferStmt: // the delayed call itself is skipped
		exprs = append(slices.Clone(x.Call.Args), x.Call.Fun)
	case *ast.DeclStmt: // a statement-level declaration is always a GenDecl
		for _, spec := range x.Decl.(*ast.GenDecl).Specs {
			if v, ok := spec.(*ast.ValueSpec); ok {
				exprs = append(exprs, v.Values...)
			}
		}
	}
	var calls []*ast.CallExpr
	for _, expr := range exprs {
		calls = append(calls, exprCalls(pass, expr)...)
	}
	return calls
}

// exprCalls returns calls that can run, skipping function bodies and the right operand
// of a short circuit decided by a constant left operand.
func exprCalls(pass *analysis.Pass, expr ast.Expr) (calls []*ast.CallExpr) {
	ast.Inspect(expr, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			calls = append(calls, n)
		case *ast.BinaryExpr:
			if v := pass.TypesInfo.Types[n.X].Value; v != nil && (n.Op == token.LAND || n.Op == token.LOR) && constant.BoolVal(v) == (n.Op == token.LOR) {
				calls = append(calls, exprCalls(pass, n.X)...)
				return false
			}
		}
		return true
	})
	return calls
}

// backgroundObjects returns the objects a helper hands to goroutines or cleanups,
// following local assignments, so a synchronous use does not count as background work.
func backgroundObjects(pass *analysis.Pass, body *ast.BlockStmt) map[types.Object]bool {
	bg := map[types.Object]bool{}
	add := func(n ast.Node) bool {
		before := len(bg)
		ast.Inspect(n, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				bg[astutil.IdentObject(pass, id)] = true
			}
			return true
		})
		return len(bg) != before
	}
	ast.Inspect(body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok && astutil.IsTestingMethod(pass, call, "Cleanup") {
			add(call)
			return false
		} else if g, ok := n.(*ast.GoStmt); ok {
			add(g)
			return false
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		return true
	})
	for changed := true; changed; {
		changed = false
		ast.Inspect(body, func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			var lhs, rhs []ast.Expr
			switch x := n.(type) {
			case *ast.AssignStmt:
				lhs, rhs = x.Lhs, x.Rhs
			case *ast.ValueSpec:
				for _, id := range x.Names {
					lhs = append(lhs, id)
				}
				rhs = x.Values
			}
			for i, l := range lhs {
				if obj := astutil.IdentObject(pass, l); obj != nil && bg[obj] {
					if len(lhs) == len(rhs) {
						changed = add(rhs[i]) || changed
					} else {
						for _, r := range rhs {
							changed = add(r) || changed
						}
					}
				}
			}
			return true
		})
	}
	return bg
}

func released(pass *analysis.Pass, call *ast.CallExpr) types.Object {
	if astutil.IsPackageFunc(pass, call, "os", "RemoveAll") && len(call.Args) == 1 {
		return astutil.IdentObject(pass, call.Args[0])
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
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
	seen := map[types.Object]bool{}
	switch x := ast.Unparen(expr).(type) {
	case *ast.SelectorExpr:
		if selection := pass.TypesInfo.Selections[x]; selection != nil && selection.Kind() == types.MethodVal && x.Sel.Name == "Close" {
			seen[astutil.IdentObject(pass, x.X)] = true
		}
	case *ast.FuncLit:
		ast.Inspect(x.Body, func(n ast.Node) bool {
			if call, ok := n.(*ast.CallExpr); ok {
				seen[released(pass, call)] = true
			}
			_, nested := n.(*ast.FuncLit)
			return !nested
		})
	}
	delete(seen, nil)
	return slices.Collect(maps.Keys(seen))
}
