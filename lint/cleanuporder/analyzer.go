// Package cleanuporder reports resources released before helper-started test components stop.
// Goroutines started directly in tests are outside its scope. Resource aliases
// and joined paths stored in variables are not followed to their sources.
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
		used := backgroundObjects(pass, fn.Body)
		arguments := map[int]bool{}
		idx := 0
		for _, field := range fn.Type.Params.List {
			for _, name := range field.Names {
				target := pass.TypesInfo.Defs[name]
				if target != nil && used[target] {
					arguments[idx] = true
				}
				for _, stmt := range fn.Body.List {
					expr, ok := stmt.(*ast.ExprStmt)
					if !ok {
						continue
					}
					call, ok := expr.X.(*ast.CallExpr)
					if !ok || !astutil.IsTestingMethod(pass, call, "Cleanup") {
						continue
					}
					recv, _ := astutil.TestingCallReceiver(pass, call)
					if target != nil && astutil.IdentObject(pass, recv) == target {
						indexes[idx] = true
					}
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
		if len(tests) != 0 {
			check(pass, resolver, helpers, tests, body)
		}
	}
	return nil, nil
}

type helper struct{ tests, used map[int]bool }

type component struct {
	pos     token.Pos
	objects map[types.Object]bool
	results map[types.Object]bool
}
type release struct {
	pos      token.Pos
	object   types.Object
	deferred bool
}

func check(pass *analysis.Pass, resolver calltarget.Resolver, helpers map[*types.Func]helper, tests map[types.Object]bool, body *ast.BlockStmt) {
	var components []component
	var releases []release
	temps := map[types.Object]*ast.CallExpr{}
	type fieldKey struct{ owner, field types.Object }
	type fieldLink struct {
		key    fieldKey
		values []types.Object
		temp   *ast.CallExpr
	}
	var fields []fieldLink
	// Objects assigned more than once cannot safely be followed.
	writes := map[types.Object]int{}
	fieldWrites := map[fieldKey]int{}
	ast.Inspect(body, func(n ast.Node) bool {
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && pass.TypesInfo.Selections[sel] != nil {
					fieldWrites[fieldKey{astutil.IdentObject(pass, sel.X), pass.TypesInfo.Selections[sel].Obj()}]++
				}
				if id, ok := lhs.(*ast.Ident); ok {
					o := astutil.IdentObject(pass, id)
					writes[o]++
					if o != nil && o.Pos() < body.Pos() {
						writes[o]++
					}
				}
			}
		case *ast.ValueSpec:
			if len(x.Values) > 0 {
				for _, id := range x.Names {
					writes[astutil.IdentObject(pass, id)]++
				}
			}
		}
		return true
	})
	stable := func(o types.Object) bool { return o != nil && writes[o] <= 1 }
	for _, stmt := range body.List {
		assignments := []*ast.AssignStmt{}
		switch x := stmt.(type) {
		case *ast.AssignStmt:
			assignments = append(assignments, x)
		case *ast.DeclStmt:
			if d, ok := x.Decl.(*ast.GenDecl); ok {
				for _, spec := range d.Specs {
					if v, ok := spec.(*ast.ValueSpec); ok && len(v.Values) > 0 {
						lhs := make([]ast.Expr, len(v.Names))
						for i, name := range v.Names {
							lhs[i] = name
						}
						assignments = append(assignments, &ast.AssignStmt{Lhs: lhs, Rhs: v.Values})
					}
				}
			}
		}
		var call *ast.CallExpr
		var lhs []ast.Expr
		switch x := stmt.(type) {
		case *ast.ExprStmt:
			call, _ = x.X.(*ast.CallExpr)
		case *ast.AssignStmt:
			if len(x.Rhs) == 1 {
				call, _ = x.Rhs[0].(*ast.CallExpr)
				lhs = x.Lhs
			}
		case *ast.DeclStmt:
			if len(assignments) == 1 && len(assignments[0].Rhs) == 1 {
				call, _ = assignments[0].Rhs[0].(*ast.CallExpr)
				lhs = assignments[0].Lhs
			}
		case *ast.DeferStmt:
			if lit, ok := x.Call.Fun.(*ast.FuncLit); ok && len(lit.Body.List) == 1 {
				for _, o := range cleanupReleases(pass, lit) {
					if stable(o) {
						releases = append(releases, release{pos: x.Pos(), object: o, deferred: true})
					}
				}
			} else if o := released(pass, x.Call); stable(o) {
				releases = append(releases, release{pos: x.Pos(), object: o, deferred: true})
			}
		}
		if call != nil {
			if h, offset := helpers[resolver.Func(pass.TypesInfo, call)], methodExprOffset(pass, resolver, call); len(h.tests) > 0 {
				matches := false
				for i := range h.tests {
					if i+offset < len(call.Args) && tests[astutil.IdentObject(pass, call.Args[i+offset])] {
						matches = true
					}
				}
				if matches {
					c := component{pos: call.Pos(), objects: map[types.Object]bool{}, results: map[types.Object]bool{}}
					for i, arg := range call.Args {
						if i < offset || !h.used[i-offset] {
							continue
						}
						for _, o := range resourceObjects(pass, temps, arg, false) {
							if stable(o) && !tests[o] {
								c.objects[o] = true
							}
						}
					}
					for _, v := range lhs {
						o := astutil.IdentObject(pass, v)
						if stable(o) {
							c.results[o] = true
						}
					}
					components = append(components, c)
				}
			}
			if astutil.IsTestingMethod(pass, call, "Cleanup") {
				recv, offset := astutil.TestingCallReceiver(pass, call)
				if tests[astutil.IdentObject(pass, recv)] && len(call.Args) == offset+1 {
					for _, o := range cleanupReleases(pass, call.Args[offset]) {
						if stable(o) {
							releases = append(releases, release{pos: call.Pos(), object: o})
						}
					}
				}
			}
		}
		for _, a := range assignments {
			if len(a.Lhs) != len(a.Rhs) {
				continue
			}
			for i, l := range a.Lhs {
				t := tempCall(pass, tests, temps, a.Rhs[i])
				if id, ok := l.(*ast.Ident); ok {
					if o := astutil.IdentObject(pass, id); stable(o) && t != nil {
						temps[o] = t
					}
				}
				if sel, ok := l.(*ast.SelectorExpr); ok {
					owner := astutil.IdentObject(pass, sel.X)
					selection := pass.TypesInfo.Selections[sel]
					if stable(owner) && selection != nil {
						key := fieldKey{owner, selection.Obj()}
						if fieldWrites[key] == 1 {
							fields = append(fields, fieldLink{key: key, values: resourceObjects(pass, temps, a.Rhs[i], false), temp: t})
						}
					}
				}
			}
		}
	}
	reportedTemps := map[token.Pos]bool{}
	for _, f := range fields {
		for _, c := range components {
			if !c.results[f.key.owner] {
				continue
			}
			for _, value := range f.values {
				if stable(value) {
					c.objects[value] = true
				}
			}
			if f.temp != nil && f.temp.Pos() > c.pos && !reportedTemps[f.temp.Pos()] {
				pass.Reportf(f.temp.Pos(), "create the temporary directory before starting the component")
				reportedTemps[f.temp.Pos()] = true
			}
		}
	}

	for _, r := range releases {
		for _, c := range components {
			if c.objects[r.object] && (r.deferred || r.pos > c.pos) {
				if r.deferred {
					pass.Reportf(r.pos, "use t.Cleanup instead of defer, registered before starting the component")
				} else {
					pass.Reportf(r.pos, "register resource cleanup before starting the component")
				}
				break
			}
		}
	}
}

// methodExprOffset is 1 when the call passes the receiver as its first argument, as in (*T).Method(recv, ...).
func methodExprOffset(pass *analysis.Pass, resolver calltarget.Resolver, call *ast.CallExpr) int {
	fun := ast.Unparen(call.Fun)
	if id, ok := fun.(*ast.Ident); ok && resolver[pass.TypesInfo.Uses[id]] != nil {
		fun = ast.Unparen(resolver[pass.TypesInfo.Uses[id]])
	}
	if sel, ok := fun.(*ast.SelectorExpr); ok && pass.TypesInfo.Selections[sel] != nil && pass.TypesInfo.Selections[sel].Kind() == types.MethodExpr {
		return 1
	}
	return 0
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
		} else if g, ok := n.(*ast.GoStmt); ok {
			add(g)
		}
		return true
	})
	for changed := true; changed; {
		changed = false
		ast.Inspect(body, func(n ast.Node) bool {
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
			for _, l := range lhs {
				if obj := astutil.IdentObject(pass, l); obj != nil && bg[obj] {
					for _, r := range rhs {
						changed = add(r) || changed
					}
					break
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

func resourceObjects(pass *analysis.Pass, temps map[types.Object]*ast.CallExpr, expr ast.Expr, inJoin bool) []types.Object {
	if obj := astutil.IdentObject(pass, expr); obj != nil {
		if _, ok := obj.(*types.Var); ok && (!inJoin || temps[obj] != nil) {
			return []types.Object{obj}
		}
		return nil
	}
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || (!astutil.IsPackageFunc(pass, call, "path/filepath", "Join") && !astutil.IsPackageFunc(pass, call, "path", "Join")) {
		return nil
	}
	var objects []types.Object
	for _, arg := range call.Args {
		objects = append(objects, resourceObjects(pass, temps, arg, true)...)
	}
	return objects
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
			if _, ok := n.(*ast.FuncLit); ok {
				return false
			}
			if call, ok := n.(*ast.CallExpr); ok {
				seen[released(pass, call)] = true
			}
			return true
		})
	}
	var objects []types.Object
	for obj := range seen {
		if obj != nil {
			objects = append(objects, obj)
		}
	}
	return objects
}
