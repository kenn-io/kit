// Package cleanuporder reports test resources released before their users stop.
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
	helpers := map[*types.Func]map[int]bool{}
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
					if identObject(pass, recv) == target {
						indexes[idx] = true
					}
				}
				idx++
			}
		}
		if obj != nil && len(indexes) > 0 {
			helpers[obj] = indexes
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
				if testingType(o) {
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

func testingType(obj types.Object) bool {
	if obj == nil {
		return false
	}
	t := types.Unalias(obj.Type())
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, ok := t.(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "testing" && (n.Obj().Name() == "T" || n.Obj().Name() == "TB")
}

func identObject(pass *analysis.Pass, expr ast.Expr) types.Object {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok {
		return nil
	}
	if o := pass.TypesInfo.Uses[id]; o != nil {
		return o
	}
	return pass.TypesInfo.Defs[id]
}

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

func check(pass *analysis.Pass, resolver calltarget.Resolver, helpers map[*types.Func]map[int]bool, tests map[types.Object]bool, body *ast.BlockStmt) {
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
					fieldWrites[fieldKey{identObject(pass, sel.X), pass.TypesInfo.Selections[sel].Obj()}]++
				}
				if id, ok := lhs.(*ast.Ident); ok {
					o := identObject(pass, id)
					writes[o]++
					if o != nil && o.Pos() < body.Pos() {
						writes[o]++
					}
				}
			}
		case *ast.ValueSpec:
			if len(x.Values) > 0 {
				for _, id := range x.Names {
					writes[identObject(pass, id)]++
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
			if o := released(pass, x.Call); stable(o) {
				releases = append(releases, release{pos: x.Pos(), object: o, deferred: true})
			}
		}
		if call != nil {
			if indexes := helpers[resolver.Func(pass.TypesInfo, call)]; len(indexes) > 0 {
				matches := false
				for i := range indexes {
					if i < len(call.Args) && tests[identObject(pass, call.Args[i])] {
						matches = true
					}
				}
				if matches {
					c := component{pos: call.Pos(), objects: map[types.Object]bool{}, results: map[types.Object]bool{}}
					for _, arg := range call.Args {
						for _, o := range resourceObjects(pass, temps, arg, false) {
							if stable(o) && !tests[o] {
								c.objects[o] = true
							}
						}
					}
					for _, v := range lhs {
						o := identObject(pass, v)
						if stable(o) {
							c.results[o] = true
						}
					}
					components = append(components, c)
				}
			}
			if astutil.IsTestingMethod(pass, call, "Cleanup") {
				recv, offset := astutil.TestingCallReceiver(pass, call)
				if tests[identObject(pass, recv)] && len(call.Args) == offset+1 {
					if lit, ok := call.Args[offset].(*ast.FuncLit); ok && len(lit.Body.List) == 1 {
						if inner := cleanupCall(lit.Body.List[0]); inner != nil {
							if o := released(pass, inner); stable(o) {
								releases = append(releases, release{pos: call.Pos(), object: o})
							}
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
					if o := identObject(pass, id); stable(o) && t != nil {
						temps[o] = t
					}
				}
				if sel, ok := l.(*ast.SelectorExpr); ok {
					owner := identObject(pass, sel.X)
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
				pass.Reportf(r.pos, "register resource cleanup before starting the component")
				break
			}
		}
	}
}

func released(pass *analysis.Pass, call *ast.CallExpr) types.Object {
	if astutil.IsPackageFunc(pass, call, "os", "RemoveAll") && len(call.Args) == 1 {
		return identObject(pass, call.Args[0])
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Close" || len(call.Args) != 0 || pass.TypesInfo.Selections[sel] == nil {
		return nil
	}
	return identObject(pass, sel.X)
}

func tempCall(pass *analysis.Pass, tests map[types.Object]bool, temps map[types.Object]*ast.CallExpr, expr ast.Expr) *ast.CallExpr {
	if id := identObject(pass, expr); id != nil {
		return temps[id]
	}
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return nil
	}
	if astutil.IsTestingMethod(pass, call, "TempDir") {
		recv, _ := astutil.TestingCallReceiver(pass, call)
		if tests[identObject(pass, recv)] {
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
	if obj := identObject(pass, expr); obj != nil {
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

func cleanupCall(stmt ast.Stmt) *ast.CallExpr {
	switch s := stmt.(type) {
	case *ast.ExprStmt:
		call, _ := s.X.(*ast.CallExpr)
		return call
	case *ast.AssignStmt:
		if len(s.Lhs) != 1 || len(s.Rhs) != 1 {
			return nil
		}
		id, ok := s.Lhs[0].(*ast.Ident)
		if !ok || id.Name != "_" {
			return nil
		}
		call, _ := s.Rhs[0].(*ast.CallExpr)
		return call
	}
	return nil
}
