// Package cleanuporder checks whether test teardown releases a resource before
// the worker using it stops. It compares straight-line registrations on one
// test and follows direct inputs to the stopped value, including field stores.
// It cannot prove that a worker is still running.
package cleanuporder

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/typeutil"

	"go.kenn.io/kit/lint/internal/astutil"
)

// Analyzer reports premature resource releases in tests and test helpers.
var Analyzer = &analysis.Analyzer{
	Name:      "cleanuporder",
	Doc:       "reports test cleanups and defers that release a resource before the worker using it stops",
	FactTypes: []analysis.Fact{new(setup)},
	Run:       run,
}

// A setup helper takes the test first. Dir and Stop are one-based registration
// positions (zero means absent). Stop belongs to the first returned value,
// or to an internal worker using the listed parameters in a void helper.
type setup struct {
	Dir, Stop int
	Wait      bool
	Args      []int
}

func (*setup) AFact()         {}
func (*setup) String() string { return "setup" }

type checker struct {
	pass  *analysis.Pass
	local map[*types.Func]*ast.FuncDecl
	facts map[*types.Func]setup
}

func run(pass *analysis.Pass) (any, error) {
	if pass.Pkg.Path() == "testing" {
		return nil, nil
	}
	c := checker{pass, make(map[*types.Func]*ast.FuncDecl), make(map[*types.Func]setup)}
	name := strings.TrimSuffix(pass.Pkg.Name(), "_test")
	var tests []*ast.FuncDecl
	for _, file := range pass.Files {
		report := name == "testutil" || strings.HasSuffix(name, "test") || astutil.IsTestFile(pass, file)
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			fn := pass.TypesInfo.Defs[fd.Name].(*types.Func)
			if isSetup(fn) {
				c.local[fn] = fd
			}
			if report {
				tests = append(tests, fd)
			}
		}
	}
	for fn, fd := range c.local {
		if fn.Exported() && !astutil.IsTestFile(pass, fd) {
			s := c.summary(fn)
			if s.Stop != 0 || s.Dir != 0 {
				pass.ExportObjectFact(fn, &s)
			}
		}
	}
	for _, fd := range tests {
		c.scan(fd.Body).report()
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if f, ok := n.(*ast.FuncLit); ok {
				c.scan(f.Body).report()
			}
			return true
		})
	}
	return nil, nil
}

// Limit dependency analysis to functions that can accept a test handle.
func isSetup(fn *types.Func) bool {
	sig := fn.Signature()
	if sig.Recv() != nil || sig.Params().Len() == 0 {
		return false
	}
	t := sig.Params().At(0).Type()
	if p, ok := t.(*types.Pointer); ok {
		n, ok := p.Elem().(*types.Named)
		return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "testing"
	}
	if !types.IsInterface(t) {
		return false
	}
	obj, _, _ := types.LookupFieldOrMethod(t, false, nil, "Cleanup")
	method, ok := obj.(*types.Func)
	return ok && testingMethod(method)
}

func testingMethod(fn *types.Func) bool {
	sig := fn.Signature()
	if sig.Recv() == nil {
		return false
	}
	if fn.Pkg() != nil && fn.Pkg().Path() == "testing" {
		return true
	}
	if !types.IsInterface(sig.Recv().Type()) {
		return false
	}
	if fn.Name() == "TempDir" {
		return sig.Params().Len() == 0 && sig.Results().Len() == 1 && types.Identical(sig.Results().At(0).Type(), types.Typ[types.String])
	}
	if sig.Params().Len() != 1 || sig.Results().Len() != 0 {
		return false
	}
	f, ok := sig.Params().At(0).Type().Underlying().(*types.Signature)
	return ok && f.Params().Len() == 0 && f.Results().Len() == 0
}

func (c *checker) summary(fn *types.Func) setup {
	if s, ok := c.facts[fn]; ok {
		return s
	}
	var s setup
	c.facts[fn] = s // A recursive call establishes no order.
	if fd := c.local[fn]; fd != nil {
		b := c.scan(fd.Body)
		s = b.setupFact(fn.Signature())
	} else if fn.Pkg() != c.pass.Pkg {
		c.pass.ImportObjectFact(fn, &s)
	}
	c.facts[fn] = s
	return s
}

// Each assignment binds a new value. A method value keeps that binding,
// whereas a closure reads the variable when the cleanup runs.
type value struct {
	name string
	uses []*value
}

type action struct {
	call              *ast.CallExpr
	owner             *types.Var
	target            *value
	captured          *types.Var
	dir, helper, wait bool
}

type body struct {
	*checker
	vars        map[*types.Var]*value
	results     map[*ast.CallExpr]*value
	actions     []action
	result      *value
	earlyReturn bool
}

func (b *body) variable(e ast.Expr) *types.Var {
	id, ok := ast.Unparen(e).(*ast.Ident)
	if !ok || id.Name == "_" {
		return nil
	}
	v, _ := b.pass.TypesInfo.ObjectOf(id).(*types.Var)
	if v == nil || astutil.IsPackageVar(v) {
		return nil
	}
	return v
}

func (b *body) get(v *types.Var) *value {
	if v != nil && b.vars[v] == nil {
		b.vars[v] = &value{name: v.Name()}
	}
	return b.vars[v]
}

func (b *body) setupFact(sig *types.Signature) setup {
	var s setup
	if b.earlyReturn {
		return s
	}
	params := sig.Params()
	for i, a := range b.actions {
		if a.owner != params.At(0) {
			continue
		}
		if a.dir {
			if s.Dir == 0 {
				s.Dir = i + 1
			}
			continue
		}
		if s.Stop != 0 || sig.Results().Len() > 0 && a.target != b.result {
			continue
		}
		for j := 1; j < params.Len(); j++ {
			if slices.Contains(a.target.uses, b.get(params.At(j))) {
				s.Args = append(s.Args, j)
			}
		}
		if b.result != nil || len(s.Args) > 0 {
			s.Stop = i + 1
			s.Wait = a.wait
		}
	}
	return s
}

// Only compare operations in the same straight-line body. In particular,
// branch-local setup need not run and a subtest has its own cleanup stack.
func (c *checker) scan(block *ast.BlockStmt) *body {
	b := &body{checker: c, vars: make(map[*types.Var]*value), results: make(map[*ast.CallExpr]*value)}
	var delayed []action
	for _, stmt := range block.List {
		switch n := stmt.(type) {
		case *ast.AssignStmt:
			b.calls(n)
			b.assign(n.Lhs, n.Rhs)
		case *ast.DeclStmt:
			b.calls(n)
			for _, spec := range n.Decl.(*ast.GenDecl).Specs {
				if v, ok := spec.(*ast.ValueSpec); ok && len(v.Values) > 0 {
					lhs := make([]ast.Expr, len(v.Names))
					for i, id := range v.Names {
						lhs[i] = id
					}
					b.assign(lhs, v.Values)
				}
			}
		case *ast.ExprStmt:
			b.calls(n)
		case *ast.ReturnStmt:
			b.calls(n)
			if len(n.Results) > 0 {
				b.result = b.input(n.Results[0])
			}
		case *ast.GoStmt:
			for _, arg := range n.Call.Args {
				b.calls(arg)
			}
			b.background(n.Call)
		case *ast.DeferStmt:
			for _, arg := range n.Call.Args {
				b.calls(arg)
			}
			if owner := b.testReceiver(n.Call, "Cleanup"); owner != nil {
				delayed = append(delayed, b.teardown(n.Call, owner, n.Call.Args[0])...)
			} else {
				b.actions = append(b.actions, b.teardown(n.Call, nil, n.Call)...)
			}
		default:
			ast.Inspect(stmt, func(node ast.Node) bool {
				_, ret := node.(*ast.ReturnStmt)
				b.earlyReturn = b.earlyReturn || ret
				_, lit := node.(*ast.FuncLit)
				return !lit && !b.earlyReturn
			})
		}
	}
	slices.Reverse(delayed)
	b.actions = append(b.actions, delayed...)
	for i, a := range b.actions {
		if a.captured != nil {
			b.actions[i].target = b.get(a.captured)
		}
	}
	return b
}

// Evaluate arguments before the enclosing registration.
func (b *body) calls(n ast.Node) {
	ast.Inspect(n, func(node ast.Node) bool {
		switch x := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.CallExpr:
			for _, arg := range x.Args {
				b.calls(arg)
			}
			b.call(x)
			return false
		}
		return true
	})
}

func (b *body) testReceiver(call *ast.CallExpr, name string) *types.Var {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return nil
	}
	fn, ok := b.pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	if !ok || !testingMethod(fn) {
		return nil
	}
	return b.variable(sel.X)
}

func (b *body) call(call *ast.CallExpr) {
	if owner := b.testReceiver(call, "Cleanup"); owner != nil {
		b.actions = append(b.actions, b.teardown(call, owner, call.Args[0])...)
		return
	}
	if owner := b.testReceiver(call, "TempDir"); owner != nil {
		v := &value{name: "t.TempDir()"}
		b.results[call] = v
		b.actions = append(b.actions, action{call: call, owner: owner, target: v, dir: true})
		return
	}
	if len(call.Args) == 0 {
		return
	}
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Go" && isGroup(b.pass.TypesInfo.TypeOf(sel.X)) {
		b.background(call)
		return
	}
	owner := b.variable(call.Args[0])
	if owner == nil {
		return
	}
	fn, ok := typeutil.Callee(b.pass.TypesInfo, call).(*types.Func)
	if !ok || !isSetup(fn.Origin()) {
		return
	}
	s := b.summary(fn.Origin())
	dir := action{call: call, owner: owner, dir: true}
	if s.Dir != 0 && s.Dir < s.Stop {
		b.actions = append(b.actions, dir)
	}
	if s.Stop != 0 {
		v := &value{name: fn.Name() + "()"}
		for _, i := range s.Args {
			if i < len(call.Args) {
				v.add(b.input(call.Args[i]))
			}
		}
		b.results[call] = v
		b.actions = append(b.actions, action{call: call, owner: owner, target: v, helper: true, wait: s.Wait})
	}
	if s.Dir > s.Stop {
		b.actions = append(b.actions, dir)
	}
}

func (v *value) add(input *value) {
	if input != nil && input != v {
		v.uses = append(v.uses, input)
	}
}

// Keep directory identity through path construction. Other call results
// are distinct handles, even when they share a constructor argument.
func (b *body) input(e ast.Expr) *value {
	if call, ok := ast.Unparen(e).(*ast.CallExpr); ok {
		if len(call.Args) > 0 && astutil.IsPackageFunc(b.pass, call, "path/filepath", "Join", "Clean") {
			return b.input(call.Args[0])
		}
		return b.results[call]
	}
	return b.get(b.variable(e))
}

func (b *body) assign(lhs, rhs []ast.Expr) {
	for i, left := range lhs {
		if i >= len(rhs) {
			break
		}
		right := ast.Unparen(rhs[i])
		if v := b.variable(left); v != nil {
			if src := b.input(right); src != nil {
				if _, copied := v.Type().Underlying().(*types.Struct); copied && b.variable(right) != nil {
					src = &value{name: v.Name(), uses: slices.Clone(src.uses)}
				}
				if call, ok := right.(*ast.CallExpr); ok && b.results[call] != nil {
					src.name = v.Name()
				}
				b.vars[v] = src
				continue
			}
			dst := &value{name: v.Name()}
			b.construct(dst, right)
			b.vars[v] = dst
			continue
		}
		switch l := left.(type) {
		case *ast.SelectorExpr:
			if dst := b.get(b.variable(l.X)); dst != nil {
				dst.add(b.input(right))
			}
		case *ast.StarExpr:
			if dst := b.get(b.variable(l.X)); dst != nil {
				b.construct(dst, right)
			}
		}
	}
}

func (b *body) construct(dst *value, e ast.Expr) {
	switch x := e.(type) {
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			b.construct(dst, x.X)
		}
	case *ast.CompositeLit:
		for _, arg := range x.Elts {
			if kv, ok := arg.(*ast.KeyValueExpr); ok {
				arg = kv.Value
			}
			dst.add(b.input(arg))
		}
	case *ast.CallExpr:
		fn := typeutil.StaticCallee(b.pass.TypesInfo, x)
		if fn == nil || fn.Signature().Recv() != nil || isSetup(fn) {
			return
		}
		for _, arg := range x.Args {
			dst.add(b.input(arg))
		}
	}
}

func isGroup(t types.Type) bool {
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	n, ok := t.(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return false
	}
	switch n.Obj().Pkg().Path() + "." + n.Obj().Name() {
	case "sync.WaitGroup", "golang.org/x/sync/errgroup.Group":
		return true
	}
	return false
}

func (b *body) background(call *ast.CallExpr) {
	var workers, inputs []*value
	if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
		if v := b.get(b.variable(sel.X)); v != nil {
			workers = append(workers, v)
		}
	}
	ast.Inspect(call, func(n ast.Node) bool {
		if id, ok := n.(*ast.Ident); ok {
			if v := b.variable(id); v != nil && !v.IsField() {
				inputs = append(inputs, b.get(v))
			}
		}
		if x, ok := n.(*ast.CallExpr); ok {
			var signal ast.Expr
			if id, ok := x.Fun.(*ast.Ident); ok && b.pass.TypesInfo.Uses[id] == types.Universe.Lookup("close") {
				signal = x.Args[0]
			} else if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Done" && isGroup(b.pass.TypesInfo.TypeOf(sel.X)) {
				signal = sel.X
			}
			if signal != nil {
				if v := b.get(b.variable(signal)); v != nil {
					workers = append(workers, v)
				}
			}
		}
		return true
	})
	for _, w := range workers {
		for _, v := range inputs {
			w.add(v)
		}
	}
}

// Record one action per explicit operation. Closing a field of a fixture
// doesn't establish that the fixture itself is stopped.
func (b *body) teardown(call *ast.CallExpr, owner *types.Var, expr ast.Expr) []action {
	var out []action
	if c, ok := expr.(*ast.CallExpr); ok {
		if _, ok := c.Fun.(*ast.FuncLit); ok {
			expr = c.Fun
		}
	}
	_, closure := expr.(*ast.FuncLit)
	add := func(e ast.Expr, wait bool) {
		v := b.variable(e)
		if v == nil {
			return
		}
		a := action{call: call, owner: owner, wait: wait, target: b.get(v)}
		if closure {
			a.captured = v
		}
		out = append(out, a)
	}
	method := func(e ast.Expr) {
		s, ok := e.(*ast.SelectorExpr)
		if !ok || b.pass.TypesInfo.Selections[s] == nil || b.pass.TypesInfo.Selections[s].Kind() != types.MethodVal {
			return
		}
		switch s.Sel.Name {
		case "Stop", "Close", "Shutdown", "Release", "Terminate", "Kill", "Destroy":
			add(s.X, false)
		case "Wait":
			if isGroup(b.pass.TypesInfo.TypeOf(s.X)) {
				recv := s.X
				if field, ok := recv.(*ast.SelectorExpr); ok {
					recv = field.X
				}
				add(recv, true)
			}
		}
	}
	if !closure {
		if c, ok := expr.(*ast.CallExpr); ok {
			if astutil.IsPackageFunc(b.pass, c, "os", "Remove", "RemoveAll") {
				add(c.Args[0], false)
			} else {
				method(c.Fun)
			}
		} else {
			method(expr)
		}
		return out
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return x == expr
		case *ast.CallExpr:
			method(x.Fun)
			if astutil.IsPackageFunc(b.pass, x, "os", "Remove", "RemoveAll") {
				add(x.Args[0], false)
			}
		case *ast.UnaryExpr:
			if x.Op == token.ARROW {
				add(x.X, true)
			}
		}
		return true
	})
	return out
}

// Go runs defers before all test cleanups and cleanups in reverse order.
// Only the first TempDir on a test registers removal of its shared parent.
func (b *body) report() {
	first := map[*types.Var]int{}
	for i, r := range b.actions {
		limit := i
		if r.owner == nil {
			limit = len(b.actions)
		}
		if r.dir {
			if earlier, ok := first[r.owner]; ok {
				limit = earlier
			} else {
				first[r.owner] = i
			}
		}
		if r.target == nil || r.wait {
			continue
		}
		for _, stop := range b.actions[:limit] {
			if stop.call == r.call || stop.owner == nil || stop.dir || (r.owner != nil && stop.owner != r.owner) || !slices.Contains(stop.target.uses, r.target) {
				continue
			}
			line := b.pass.Fset.Position(stop.call.Pos()).Line
			user, res := stop.target.name, r.target.name
			switch {
			case r.owner == nil:
				b.pass.Reportf(r.call.Pos(), "defer releases %s before the cleanup registered at line %d stops %s, which uses it; release it in a t.Cleanup registered before line %d", res, line, user, line)
			case r.dir:
				b.pass.Reportf(r.call.Pos(), "t.TempDir is called after the cleanup registered at line %d for %s, so Go removes the directory while %s still uses it; call t.TempDir before line %d", line, user, user, line)
			case r.helper:
				b.pass.Reportf(r.call.Pos(), "%s() registers a cleanup that runs before the cleanup registered at line %d stops %s, which uses %s; call it before line %d", typeutil.Callee(b.pass.TypesInfo, r.call).Name(), line, user, res, line)
			default:
				b.pass.Reportf(r.call.Pos(), "this cleanup releases %s before the cleanup registered at line %d stops %s, which uses it; register it before line %d", res, line, user, line)
			}
			break
		}
	}
}
