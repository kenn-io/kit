// Package cleanuporder reports resources released before helper-started test components stop.
// Resource arguments are not traced through fields, aliases, or joined-path variables.
// For filepath.Join and path.Join, only the first operand is treated as the released resource, so Join("", dir) is not followed.
// A variable reassigned between a release and a helper call is treated as one resource; use a separate variable for the second.
// Goroutines started directly in tests are outside its scope. Helpers must
// register cleanup directly; wrappers that delegate are not followed.
// A helper using one result from a multi-result call can cause a false warning for another argument.
// Components started with a captured parent test inside a subtest are not followed.
// Any other object's Stop, Shutdown, or Wait after the helper call counts as stopping the component, so unrelated stops can hide a warning.
// Releases inside nested functions in a cleanup callback are not followed.
// Resource uses in uncalled closures can be missed.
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
			helpers[obj] = helper{tests: indexes, used: arguments}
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
}

type component struct {
	pos     token.Pos
	objects map[types.Object]bool
}
type release struct {
	pos      token.Pos
	object   types.Object
	direct   bool // runs at its own position, so only stops before it count
	deferred bool // otherwise registered with t.Cleanup, which runs after the helper's cleanup when registered first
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
	reportReleases(pass, components, releases, body)
}

// callReleases returns the releases a top-level call performs directly or registers with t.Cleanup.
func callReleases(pass *analysis.Pass, tests map[types.Object]bool, call *ast.CallExpr) []release {
	if obj := released(pass, call); obj != nil {
		return []release{{pos: call.Pos(), object: obj, direct: true}}
	}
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
func reportReleases(pass *analysis.Pass, components []component, releases []release, body *ast.BlockStmt) {
	for _, r := range releases {
		for _, c := range components {
			if !c.objects[r.object] || stoppedBeforeRelease(pass, body, c, r) {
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

func stoppedBeforeRelease(pass *analysis.Pass, body *ast.BlockStmt, c component, r release) bool {
	stops := func(call *ast.CallExpr) bool { return stopCall(pass, r.object, call) }
	for _, stmt := range body.List {
		if stmt.Pos() > c.pos && (scheduledStop(pass, stmt, r, stops) || slices.ContainsFunc(nestedStatementCalls(stmt, false), func(call *ast.CallExpr) bool {
			return stops(call) && (!r.direct || call.Pos() < r.pos)
		})) {
			return true
		}
	}
	for _, stmt := range body.List {
		if stmt.Pos() != r.pos {
			continue
		}
		var lit *ast.FuncLit
		switch x := stmt.(type) {
		case *ast.DeferStmt:
			lit, _ = ast.Unparen(x.Call.Fun).(*ast.FuncLit)
		case *ast.ExprStmt:
			if call, ok := x.X.(*ast.CallExpr); ok && len(call.Args) == 1 {
				lit, _ = ast.Unparen(call.Args[0]).(*ast.FuncLit)
			}
		}
		if lit == nil {
			continue
		}
		if stopsBeforeRelease(pass, lit, r.object, stops) {
			return true
		}
	}
	return false
}

// stopCall reports whether call stops something other than the released resource.
func stopCall(pass *analysis.Pass, released types.Object, call *ast.CallExpr) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || pass.TypesInfo.Selections[sel] == nil || astutil.IdentObject(pass, sel.X) == released {
		return false
	}
	switch sel.Sel.Name {
	case "Stop", "Shutdown", "Wait":
		return true
	}
	return false
}

// scheduledStop reports whether a defer or t.Cleanup statement stops a component before release r runs.
// Defers run before cleanups, last registered first within each kind.
func scheduledStop(pass *analysis.Pass, stmt ast.Stmt, r release, stops func(*ast.CallExpr) bool) bool {
	calls, deferred := scheduledCalls(pass, stmt)
	if r.direct || !slices.ContainsFunc(calls, stops) {
		return false
	}
	return deferred && !r.deferred || deferred == r.deferred && stmt.Pos() > r.pos
}

// scheduledCalls returns the calls a defer or t.Cleanup statement schedules, and whether it is a defer.
func scheduledCalls(pass *analysis.Pass, stmt ast.Stmt) ([]*ast.CallExpr, bool) {
	var body ast.Expr
	switch x := stmt.(type) {
	case *ast.DeferStmt:
		if lit, ok := ast.Unparen(x.Call.Fun).(*ast.FuncLit); ok {
			return litCalls(lit), true
		}
		return []*ast.CallExpr{x.Call}, true
	case *ast.ExprStmt:
		if call, ok := x.X.(*ast.CallExpr); ok && astutil.IsTestingMethod(pass, call, "Cleanup") && len(call.Args) == 1 {
			body = ast.Unparen(call.Args[0])
		}
	}
	switch x := body.(type) {
	case *ast.FuncLit:
		return litCalls(x), false
	case *ast.SelectorExpr:
		return []*ast.CallExpr{{Fun: x}}, false
	}
	return nil, false
}

// litCalls returns the calls in a closure that always run.
func litCalls(lit *ast.FuncLit) []*ast.CallExpr {
	var calls []*ast.CallExpr
	for _, s := range lit.Body.List {
		calls = append(calls, nestedStatementCalls(s, false)...)
	}
	return calls
}

// stopsBeforeRelease reports whether a stop that always runs precedes the
// release of obj in a closure. A release that may not run still counts as one.
func stopsBeforeRelease(pass *analysis.Pass, lit *ast.FuncLit, obj types.Object, stops func(*ast.CallExpr) bool) bool {
	for _, s := range lit.Body.List {
		always := nestedStatementCalls(s, false)
		for _, call := range nestedStatementCalls(s, true) {
			if released(pass, call) == obj {
				return false
			}
			if stops(call) && slices.Contains(always, call) {
				return true
			}
		}
	}
	return false
}

// ifInit returns an if statement's init statement, which always runs, in place of the branches, which may not.
func ifInit(stmt ast.Stmt) ast.Stmt {
	if x, ok := stmt.(*ast.IfStmt); ok && x.Init != nil {
		return x.Init
	}
	return stmt
}

// nestedStatementCalls returns the calls in a statement, skipping the right
// operand of && and || unless all is set.
func nestedStatementCalls(stmt ast.Stmt, all bool) []*ast.CallExpr {
	switch stmt = ifInit(stmt); stmt.(type) {
	case *ast.ExprStmt, *ast.AssignStmt:
	default:
		return nil
	}
	var calls []*ast.CallExpr
	skip := map[ast.Node]bool{}
	ast.Inspect(stmt, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok || skip[n] {
			return false
		}
		if b, ok := n.(*ast.BinaryExpr); ok && (b.Op == token.LAND || b.Op == token.LOR) && !all {
			skip[b.Y] = true
		}
		if call, ok := n.(*ast.CallExpr); ok {
			calls = append(calls, call)
		}
		return true
	})
	return calls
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
	for i, arg := range args {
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
	var exprs []ast.Expr
	switch x := ifInit(stmt).(type) {
	case *ast.ExprStmt:
		exprs = []ast.Expr{x.X}
	case *ast.AssignStmt:
		exprs = x.Rhs
	}
	var calls []*ast.CallExpr
	for _, expr := range exprs {
		if call, ok := ast.Unparen(expr).(*ast.CallExpr); ok {
			calls = append(calls, call)
		}
	}
	return calls
}

// backgroundObjects returns the objects a helper hands to goroutines or cleanups,
// following local assignments, so a synchronous use does not count as background work.
func backgroundObjects(pass *analysis.Pass, body *ast.BlockStmt) map[types.Object]bool {
	bg := map[types.Object]bool{}
	add := func(n ast.Node) bool {
		before := len(bg)
		markIdents(pass, n, bg)
		return len(bg) != before
	}
	ast.Inspect(body, func(n ast.Node) bool {
		if nodes := backgroundNodes(pass, n); nodes != nil {
			for _, x := range nodes {
				add(x)
			}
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
			x, ok := n.(*ast.AssignStmt)
			if !ok {
				return true
			}
			for i, l := range x.Lhs {
				if obj := astutil.IdentObject(pass, l); obj != nil && bg[obj] {
					if len(x.Lhs) == len(x.Rhs) {
						changed = add(x.Rhs[i]) || changed
					} else {
						for _, r := range x.Rhs {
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

// markIdents records the objects under n, skipping len of a plain string
// identifier, whose result is a number that cannot use the resource.
func markIdents(pass *analysis.Pass, n ast.Node, bg map[types.Object]bool) {
	ast.Inspect(n, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CallExpr:
			return !isStringLen(pass, x)
		case *ast.Ident:
			bg[astutil.IdentObject(pass, x)] = true
		}
		return true
	})
}

// isStringLen reports a call of the built-in len on a plain string identifier.
func isStringLen(pass *analysis.Pass, call *ast.CallExpr) bool {
	fn, ok := call.Fun.(*ast.Ident)
	if !ok || len(call.Args) != 1 {
		return false
	}
	if b, ok := pass.TypesInfo.Uses[fn].(*types.Builtin); !ok || b.Name() != "len" {
		return false
	}
	arg, ok := call.Args[0].(*ast.Ident)
	if !ok {
		return false
	}
	basic, ok := pass.TypesInfo.TypeOf(arg).Underlying().(*types.Basic)
	return ok && basic.Info()&types.IsString != 0
}

// backgroundNodes returns the nodes a go statement or t.Cleanup call uses in the background.
func backgroundNodes(pass *analysis.Pass, n ast.Node) []ast.Node {
	if g, ok := n.(*ast.GoStmt); ok {
		return []ast.Node{g}
	}
	call, ok := n.(*ast.CallExpr)
	if !ok || !astutil.IsTestingMethod(pass, call, "Cleanup") {
		return nil
	}
	return cleanupUses(pass, call)
}

// cleanupUses returns the identifiers a t.Cleanup call uses.
// A reporting call such as t.Log(db, t.Name()) counts only the arguments that call something, as in t.Log(db.Ping()).
func cleanupUses(pass *analysis.Pass, call *ast.CallExpr) []ast.Node {
	nodes := []ast.Node{}
	ast.Inspect(call, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok && astutil.IsTestingMethod(pass, c, "Log", "Logf", "Error", "Errorf", "Fatal", "Fatalf", "Skip", "Skipf") {
			for _, arg := range c.Args {
				if hasCall(arg) {
					nodes = append(nodes, arg)
				}
			}
			return false
		}
		if id, ok := n.(*ast.Ident); ok {
			nodes = append(nodes, id)
		}
		return true
	})
	return nodes
}

func hasCall(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		_, ok := n.(*ast.CallExpr)
		found = found || ok
		return !found
	})
	return found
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
	seen := map[types.Object]bool{}
	switch x := ast.Unparen(expr).(type) {
	case *ast.SelectorExpr:
		if selection := pass.TypesInfo.Selections[x]; selection != nil && selection.Kind() == types.MethodVal && x.Sel.Name == "Close" {
			seen[astutil.IdentObject(pass, x.X)] = true
		}
	case *ast.FuncLit:
		for _, s := range x.Body.List {
			for _, call := range nestedStatementCalls(s, true) {
				seen[released(pass, call)] = true
			}
		}
	}
	delete(seen, nil)
	return slices.Collect(maps.Keys(seen))
}
