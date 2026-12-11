// Package cleanuporder reports resources released before helper-started test components stop.
// Resource arguments are not traced through fields, aliases, or joined-path variables.
// A direct release before the helper call warns unless the variable is reassigned between them.
// Reassigning a resource variable after a helper call can cause a false warning.
// Goroutines started directly in tests are outside its scope. Helpers must
// register cleanup directly; wrappers that delegate are not followed.
// Any field of a returned component can trigger a TempDir warning; call
// TempDir before the helper to register its cleanup first. Review functions with
// several test parameters, closures invoked in place, conditional registrations,
// helper calls and releases in nested blocks, subtest closures using the outer test,
// cross-package helpers, and TempDir calls in short-circuit operands by hand. A returned stop function
// counts as a join when its body calls Wait or receives from a channel, even on
// something unrelated; stop functions that are aliased, called conditionally, or
// called inside closures are not followed.
package cleanuporder

import (
	"go/ast"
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
		indexes, temp := map[int]bool{}, map[int]bool{}
		used := backgroundObjects(pass, fn.Body)
		arguments, results := map[int]bool{}, map[int]bool{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			if ret, ok := n.(*ast.ReturnStmt); ok {
				for i, expr := range ret.Results {
					if obj := astutil.IdentObject(pass, expr); obj != nil && used[obj] {
						results[i] = true
					}
				}
			}
			return true
		})
		idx := 0
		for _, field := range fn.Type.Params.List {
			for _, name := range field.Names {
				target := pass.TypesInfo.Defs[name]
				if target != nil && used[target] {
					arguments[idx] = true
				}
				if i := cleanupIndex(pass, fn.Body, target); i >= 0 {
					indexes[idx] = true
					temp[idx] = len(tempDirCalls(pass, map[types.Object]bool{target: true}, fn.Body.List[:i])) > 0
				}
				idx++
			}
		}
		if obj != nil && len(indexes) > 0 {
			helpers[obj] = helper{tests: indexes, temp: temp, used: arguments, results: results, joins: returnJoins(pass, fn.Body), params: idx, variadic: obj.Type().(*types.Signature).Variadic()}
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
	tests, temp, used, results, joins map[int]bool
	params                            int
	variadic                          bool
}

type component struct {
	pos     token.Pos
	objects map[types.Object]bool
	results map[types.Object]bool
	stops   map[types.Object]bool
	stopped token.Pos
	temp    bool
}
type release struct {
	pos      token.Pos
	object   types.Object
	deferred bool
	cleanup  bool // registered with t.Cleanup, which runs after the helper's cleanup when registered first
}

func check(pass *analysis.Pass, resolver calltarget.Resolver, helpers map[*types.Func]helper, tests map[types.Object]bool, body *ast.BlockStmt) {
	var components []component
	var releases []release
	temps := map[types.Object]*ast.CallExpr{}
	firstTemp := firstPos(tempDirCalls(pass, tests, body.List))
	for _, stmt := range body.List {
		markStopped(pass, components, stmt)
		if d, ok := stmt.(*ast.DeferStmt); ok {
			if lit, ok := d.Call.Fun.(*ast.FuncLit); ok {
				for _, obj := range cleanupReleases(pass, lit) {
					releases = append(releases, release{pos: d.Pos(), object: obj, deferred: true})
				}
			} else if obj := released(pass, d.Call); obj != nil {
				releases = append(releases, release{pos: d.Pos(), object: obj, deferred: true})
			}
		}
		for _, a := range statementAssignments(stmt) {
			for i, rhs := range a.Rhs {
				call, ok := rhs.(*ast.CallExpr)
				if !ok {
					continue
				}
				lhs := a.Lhs
				if len(a.Rhs) > 1 {
					lhs = a.Lhs[i : i+1]
				}
				if c := startedComponent(pass, resolver, helpers, tests, call, lhs); c != nil {
					components = append(components, *c)
					if c.temp && (firstTemp == 0 || call.Pos() < firstTemp) {
						firstTemp = call.Pos()
					}
				}
				if astutil.IsTestingMethod(pass, call, "Cleanup") {
					recv, offset := astutil.TestingCallReceiver(pass, call)
					if tests[astutil.IdentObject(pass, recv)] && len(call.Args) == offset+1 {
						for _, obj := range cleanupReleases(pass, call.Args[offset]) {
							releases = append(releases, release{pos: call.Pos(), object: obj, cleanup: true})
						}
					}
				}
				if obj := released(pass, call); obj != nil {
					releases = append(releases, release{pos: call.Pos(), object: obj})
				}
			}
			if len(a.Lhs) != len(a.Rhs) {
				continue
			}
			for i, lhs := range a.Lhs {
				t := tempCall(pass, tests, temps, a.Rhs[i])
				if t == nil {
					continue
				}
				if id, ok := lhs.(*ast.Ident); ok {
					temps[astutil.IdentObject(pass, id)] = t
				}
				if sel, ok := lhs.(*ast.SelectorExpr); ok {
					owner := astutil.IdentObject(pass, sel.X)
					for _, c := range components {
						// The first unconditional TempDir call on a test registered the removal; later calls on it share its parent.
						if c.results[owner] && t.Pos() > c.pos && (firstTemp == 0 || firstTemp >= c.pos) {
							pass.Reportf(t.Pos(), "create the temporary directory before starting the component")
							break
						}
					}
				}
			}
		}
	}
	reportReleases(pass, components, releases, assignmentPositions(pass, body))
}

// reportReleases warns about releases that run before the component they feed stops.
// A direct release ahead of the helper call counts unless the resource was reassigned in between.
func reportReleases(pass *analysis.Pass, components []component, releases []release, assigns map[types.Object][]token.Pos) {
	for _, r := range releases {
		for _, c := range components {
			if !c.objects[r.object] {
				continue
			}
			after := r.pos > c.pos && !c.joinedBefore(r.pos)
			before := r.pos < c.pos && !r.cleanup && !reassignedBetween(assigns[r.object], r.pos, c.pos)
			if r.deferred {
				pass.Reportf(r.pos, "use t.Cleanup instead of defer, registered before starting the component")
			} else if after || before {
				pass.Reportf(r.pos, "register resource cleanup before starting the component")
			} else {
				continue
			}
			break
		}
	}
}

// assignmentPositions returns where each variable is assigned in body, closures included.
func assignmentPositions(pass *analysis.Pass, body *ast.BlockStmt) map[types.Object][]token.Pos {
	assigns := map[types.Object][]token.Pos{}
	ast.Inspect(body, func(n ast.Node) bool {
		if a, ok := n.(*ast.AssignStmt); ok {
			for _, l := range a.Lhs {
				if obj := astutil.IdentObject(pass, l); obj != nil {
					assigns[obj] = append(assigns[obj], a.Pos())
				}
			}
		}
		return true
	})
	return assigns
}

func reassignedBetween(positions []token.Pos, from, to token.Pos) bool {
	return slices.ContainsFunc(positions, func(p token.Pos) bool { return p > from && p < to })
}

// startedComponent describes the component a helper call starts, if the call
// hands one of the tests to a helper that registers cleanup on it.
func startedComponent(pass *analysis.Pass, resolver calltarget.Resolver, helpers map[*types.Func]helper, tests map[types.Object]bool, call *ast.CallExpr, lhs []ast.Expr) *component {
	h := helpers[resolver.Func(pass.TypesInfo, call)]
	matches, temp := false, false
	for i := range h.tests {
		if i < len(call.Args) && tests[astutil.IdentObject(pass, call.Args[i])] {
			matches, temp = true, temp || h.temp[i]
		}
	}
	if !matches {
		return nil
	}
	c := &component{pos: call.End(), temp: temp, objects: map[types.Object]bool{}, results: resultObjects(pass, lhs, h.results), stops: resultObjects(pass, lhs, h.joins)}
	for i, arg := range call.Args {
		if h.variadic && i >= h.params {
			i = h.params - 1
		}
		if h.used[i] {
			if obj := resourceObject(pass, arg); obj != nil && !tests[obj] {
				c.objects[obj] = true
			}
		}
	}
	return c
}

// cleanupIndex returns the index of the first top-level t.Cleanup statement on target, or -1.
func cleanupIndex(pass *analysis.Pass, body *ast.BlockStmt, target types.Object) int {
	for i, stmt := range body.List {
		expr, ok := stmt.(*ast.ExprStmt)
		if !ok || target == nil {
			continue
		}
		if call, ok := expr.X.(*ast.CallExpr); ok && astutil.IsTestingMethod(pass, call, "Cleanup") {
			recv, _ := astutil.TestingCallReceiver(pass, call)
			if astutil.IdentObject(pass, recv) == target {
				return i
			}
		}
	}
	return -1
}

// tempDirCalls returns the TempDir calls on a test in the statements' expressions, skipping function literals.
func tempDirCalls(pass *analysis.Pass, tests map[types.Object]bool, stmts []ast.Stmt) []*ast.CallExpr {
	var calls []*ast.CallExpr
	for _, stmt := range stmts {
		for _, a := range statementAssignments(stmt) {
			for _, expr := range a.Rhs {
				ast.Inspect(expr, func(n ast.Node) bool {
					if _, ok := n.(*ast.FuncLit); ok {
						return false
					}
					if call, ok := n.(*ast.CallExpr); ok && astutil.IsTestingMethod(pass, call, "TempDir") {
						recv, _ := astutil.TestingCallReceiver(pass, call)
						if tests[astutil.IdentObject(pass, recv)] {
							calls = append(calls, call)
						}
					}
					return true
				})
			}
		}
	}
	return calls
}

// statementAssignments exposes calls uniformly; expression statements have a nil destination.
func statementAssignments(stmt ast.Stmt) []*ast.AssignStmt {
	switch x := stmt.(type) {
	case *ast.ExprStmt:
		return []*ast.AssignStmt{{Lhs: []ast.Expr{nil}, Rhs: []ast.Expr{x.X}}}
	case *ast.AssignStmt:
		return []*ast.AssignStmt{x}
	case *ast.DeclStmt:
		d, ok := x.Decl.(*ast.GenDecl)
		if !ok {
			return nil
		}
		var result []*ast.AssignStmt
		for _, spec := range d.Specs {
			v, ok := spec.(*ast.ValueSpec)
			if !ok {
				continue
			}
			lhs := make([]ast.Expr, len(v.Names))
			for i, name := range v.Names {
				lhs[i] = name
			}
			result = append(result, &ast.AssignStmt{Lhs: lhs, Rhs: v.Values})
		}
		return result
	}
	return nil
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

func tempCall(pass *analysis.Pass, tests map[types.Object]bool, temps map[types.Object]*ast.CallExpr, expr ast.Expr) *ast.CallExpr {
	if id := astutil.IdentObject(pass, expr); id != nil {
		return temps[id]
	}
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return nil
	}
	if astutil.IsTestingMethod(pass, call, "TempDir") {
		recv, _ := astutil.TestingCallReceiver(pass, call)
		if tests[astutil.IdentObject(pass, recv)] {
			return call
		}
		return nil
	}
	if astutil.IsPackageFunc(pass, call, "path/filepath", "Join") || astutil.IsPackageFunc(pass, call, "path", "Join") {
		for _, arg := range call.Args {
			if t := tempCall(pass, tests, temps, arg); t != nil {
				return t
			}
		}
	}
	return nil
}

func resourceObject(pass *analysis.Pass, expr ast.Expr) types.Object {
	if obj := astutil.IdentObject(pass, expr); obj != nil {
		if _, ok := obj.(*types.Var); ok {
			return obj
		}
		return nil
	}
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if ok && len(call.Args) > 0 && (astutil.IsPackageFunc(pass, call, "path/filepath", "Join") || astutil.IsPackageFunc(pass, call, "path", "Join")) {
		return resourceObject(pass, call.Args[0])
	}
	return nil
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

// joinedBefore reports whether a stop function that joins the component ran before pos.
func (c component) joinedBefore(pos token.Pos) bool { return c.stopped != 0 && pos > c.stopped }

// markStopped records when a top-level call to a joining stop function returns.
func markStopped(pass *analysis.Pass, components []component, stmt ast.Stmt) {
	expr, ok := stmt.(*ast.ExprStmt)
	if !ok {
		return
	}
	call, ok := expr.X.(*ast.CallExpr)
	if !ok {
		return
	}
	for i := range components {
		if c := &components[i]; c.stopped == 0 && c.stops[astutil.IdentObject(pass, call.Fun)] {
			c.stopped = call.End()
		}
	}
}

// firstPos returns the earliest position of the calls, or zero when there are none.
func firstPos(calls []*ast.CallExpr) (first token.Pos) {
	for _, call := range calls {
		if first == 0 || call.Pos() < first {
			first = call.Pos()
		}
	}
	return first
}

// resultObjects returns the variables receiving the call results flagged in want.
func resultObjects(pass *analysis.Pass, lhs []ast.Expr, want map[int]bool) map[types.Object]bool {
	objects := map[types.Object]bool{}
	for i, l := range lhs {
		if obj := astutil.IdentObject(pass, l); want[i] && obj != nil {
			objects[obj] = true
		}
	}
	return objects
}

// returnJoins flags the results of a helper that are stop functions joining background work.
func returnJoins(pass *analysis.Pass, body *ast.BlockStmt) map[int]bool {
	joins := map[int]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		if ret, ok := n.(*ast.ReturnStmt); ok {
			for i, expr := range ret.Results {
				joins[i] = joins[i] || joinsOnReturn(pass, body, expr)
			}
		}
		_, nested := n.(*ast.FuncLit)
		return !nested
	})
	return joins
}

// joinsOnReturn reports whether a returned function, or a local variable holding
// a function literal, waits on a WaitGroup-style Wait call or a channel receive.
func joinsOnReturn(pass *analysis.Pass, body *ast.BlockStmt, expr ast.Expr) bool {
	lit, _ := ast.Unparen(expr).(*ast.FuncLit)
	if obj := astutil.IdentObject(pass, expr); lit == nil && obj != nil {
		ast.Inspect(body, func(n ast.Node) bool {
			if a, ok := n.(*ast.AssignStmt); ok && len(a.Lhs) == len(a.Rhs) {
				for i, l := range a.Lhs {
					if f, ok := a.Rhs[i].(*ast.FuncLit); ok && astutil.IdentObject(pass, l) == obj {
						lit = f
					}
				}
			}
			return true
		})
	}
	joined := false
	if lit != nil {
		ast.Inspect(lit.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.UnaryExpr:
				joined = joined || x.Op == token.ARROW
			case *ast.CallExpr:
				sel, ok := x.Fun.(*ast.SelectorExpr)
				joined = joined || ok && sel.Sel.Name == "Wait" && len(x.Args) == 0
			}
			return !joined
		})
	}
	return joined
}
