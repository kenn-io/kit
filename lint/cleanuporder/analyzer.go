// Package cleanuporder reports test teardown that releases a resource before
// the component using it has stopped.
//
// Deferred calls run before test cleanups, which run in reverse registration
// order. The first t.TempDir call registers removal of a shared parent. A test
// that registers a worker's stop before its database or directory cleanup can
// therefore close the database or remove the directory under a live worker.
//
// The check compares registrations within one function body. It infers uses
// from construction, field stores, channel sends and goroutines. A dependency
// does not prove the worker is still running. Helpers that register Cleanup
// propagate that fact across packages. TempDir alone is not a stop.
//
// Reports are limited to _test.go files and packages named testutil or ending
// in "test".
package cleanuporder

import (
	"cmp"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/types/typeutil"

	"go.kenn.io/kit/lint/internal/astutil"
)

// Analyzer reports test teardown that releases a resource before the
// component using it stops.
var Analyzer = &analysis.Analyzer{
	Name:      "cleanuporder",
	Doc:       "reports test cleanups and defers that remove a directory or close a resource before the component using it stops",
	FactTypes: []analysis.Fact{new(registersCleanup)},
	Run:       run,
}

// registersCleanup marks a function that registers a test cleanup on a
// testing value, directly or through another such function.
type registersCleanup struct{}

func (*registersCleanup) AFact()         {}
func (*registersCleanup) String() string { return "registersCleanup" }

var releaseMethods = []string{"Close", "Shutdown", "Stop", "Release", "Remove", "RemoveAll", "Terminate", "Kill", "Destroy"}

func run(pass *analysis.Pass) (any, error) {
	helperPackage := isHelperPackage(pass.Pkg.Name())
	if pass.Pkg.Path() == "testing" || (!helperPackage && !importsTesting(pass.Pkg, map[*types.Package]bool{})) {
		return nil, nil
	}
	var decls []*ast.FuncDecl
	for _, f := range pass.Files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Body != nil {
				decls = append(decls, fd)
			}
		}
	}
	registering, dirs := exportFacts(pass, decls)
	for _, fd := range decls {
		if helperPackage || astutil.IsTestFile(pass, fd) {
			c := checker{pass: pass, registering: registering, dirs: dirs}
			c.check(fd)
		}
	}
	return nil, nil
}

func importsTesting(pkg *types.Package, seen map[*types.Package]bool) bool {
	if pkg.Path() == "testing" {
		return true
	}
	if seen[pkg] {
		return false
	}
	seen[pkg] = true
	return slices.ContainsFunc(pkg.Imports(), func(p *types.Package) bool { return importsTesting(p, seen) })
}

func isHelperPackage(name string) bool {
	name = strings.TrimSuffix(name, "_test")
	return name == "testutil" || strings.HasSuffix(name, "test")
}

// exportFacts propagates cleanup registration through the local call graph.
// Separately remember local helpers that create a shared TempDir on their
// first argument, including straight-line wrappers that pass it through.
func exportFacts(pass *analysis.Pass, decls []*ast.FuncDecl) (map[*types.Func]bool, map[*types.Func]bool) {
	callers := map[*types.Func][]*types.Func{}
	forward := map[*types.Func][]*types.Func{}
	var stops, dirs []*types.Func
	for _, fd := range decls {
		fn, ok := pass.TypesInfo.Defs[fd.Name].(*types.Func)
		if !ok {
			continue
		}
		var param *types.Var
		if params := fn.Signature().Params(); params.Len() > 0 {
			param = params.At(0)
		}
		ast.PreorderStack(fd.Body, nil, func(n ast.Node, stack []ast.Node) bool {
			if _, lit := n.(*ast.FuncLit); lit {
				return false
			}
			// An earlier return or stop makes the directory order uncertain.
			if _, ret := n.(*ast.ReturnStmt); ret && len(stack) > 1 {
				param = nil
			}
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			callee, ok := typeutil.Callee(pass.TypesInfo, call).(*types.Func)
			if !ok {
				return true
			}
			callee = callee.Origin()
			k := registrationKind(pass, nil, callee)
			if k == kindCleanup || k == kindHelper {
				stops = append(stops, fn)
				param = nil
			} else if callee.Pkg() == pass.Pkg {
				callers[callee] = append(callers[callee], fn)
			}
			if param == nil || !straightLine(stack) {
				return true
			}
			if k == kindTempDir {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && pass.TypesInfo.Uses[identOf(sel.X)] == param {
					dirs = append(dirs, fn)
				}
			} else if callee.Pkg() == pass.Pkg && len(call.Args) > 0 && pass.TypesInfo.Uses[identOf(call.Args[0])] == param {
				forward[callee] = append(forward[callee], fn)
			}
			return true
		})
	}
	registering := propagate(stops, callers)
	for fn := range registering {
		if fn.Exported() && !strings.HasSuffix(pass.Fset.Position(fn.Pos()).Filename, "_test.go") {
			pass.ExportObjectFact(fn, new(registersCleanup))
		}
	}
	return registering, propagate(dirs, forward)
}

func straightLine(stack []ast.Node) bool {
	for _, n := range stack {
		switch n.(type) {
		case *ast.BlockStmt, *ast.AssignStmt, *ast.ExprStmt, *ast.CallExpr, *ast.ReturnStmt,
			*ast.DeclStmt, *ast.GenDecl, *ast.ValueSpec, *ast.CompositeLit, *ast.KeyValueExpr, *ast.UnaryExpr:
		default:
			return false
		}
	}
	return true
}

func propagate(pending []*types.Func, callers map[*types.Func][]*types.Func) map[*types.Func]bool {
	seen := map[*types.Func]bool{}
	for len(pending) > 0 {
		fn := pending[0]
		pending = pending[1:]
		if !seen[fn] {
			seen[fn] = true
			pending = append(pending, callers[fn]...)
		}
	}
	return seen
}

type kind int

const (
	kindNone kind = iota
	kindCleanup
	kindTempDir
	kindHelper
)

func registrationKind(pass *analysis.Pass, registering map[*types.Func]bool, fn *types.Func) kind {
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		switch {
		case fn.Name() == "Cleanup" && isTestingMethod(fn, sig):
			return kindCleanup
		case fn.Name() == "TempDir" && isTestingMethod(fn, sig):
			return kindTempDir
		}
	}
	if fn.Pkg() != nil && fn.Pkg().Path() == "testing" {
		return kindNone
	}
	if registering[fn] || fn.Pkg() != pass.Pkg && pass.ImportObjectFact(fn, new(registersCleanup)) {
		return kindHelper
	}
	return kindNone
}

// isTestingMethod reports whether fn is a method of package testing or an
// interface method with the testing signature, such as a local TB interface.
func isTestingMethod(fn *types.Func, sig *types.Signature) bool {
	if fn.Pkg() != nil && fn.Pkg().Path() == "testing" {
		return true
	}
	if !types.IsInterface(sig.Recv().Type()) {
		return false
	}
	switch fn.Name() {
	case "Cleanup":
		if sig.Params().Len() != 1 || sig.Results().Len() != 0 {
			return false
		}
		f, ok := sig.Params().At(0).Type().Underlying().(*types.Signature)
		return ok && f.Params().Len() == 0 && f.Results().Len() == 0
	case "TempDir":
		return sig.Params().Len() == 0 && sig.Results().Len() == 1 && types.Identical(sig.Results().At(0).Type(), types.Typ[types.String])
	}
	return false
}

// A node is a variable, a registration call, or the identifier at which
// a struct argument was copied.
type node any

type useEdge struct {
	to  node
	pos token.Pos
}

type branchStep struct {
	stmt ast.Node
	arm  ast.Node
}

type checker struct {
	pass        *analysis.Pass
	registering map[*types.Func]bool
	dirs        map[*types.Func]bool
	uses        map[node][]useEdge         // u uses each e.to at e.pos
	defs        map[*types.Var][]token.Pos // positions that assign a whole variable
	definers    map[node][]*types.Var      // variables assigned directly from a registration call
	siblings    map[state][]*types.Var
	kinds       map[*ast.CallExpr]kind
	dirTest     map[*ast.CallExpr]types.Object
}

type registration struct {
	pos  token.Pos
	read token.Pos
	call *ast.CallExpr
	kind kind
	// comp holds what this teardown stops or still needs while it runs.
	comp []node
	// rel holds what this teardown destroys.
	rel      []node
	deferred bool
	branch   []branchStep
	uses     map[state]node // first component that reaches each resource, computed once
}

func (c *checker) check(fd *ast.FuncDecl) {
	var hasStop bool
	c.kinds = map[*ast.CallExpr]kind{}
	c.dirTest = map[*ast.CallExpr]types.Object{}
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		fn, ok := typeutil.Callee(c.pass.TypesInfo, call).(*types.Func)
		if ok {
			fn = fn.Origin()
			k := registrationKind(c.pass, c.registering, fn)
			if k == kindTempDir {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
					c.dirTest[call] = c.pass.TypesInfo.Uses[identOf(sel.X)]
				}
			} else if c.dirs[fn] && len(call.Args) > 0 {
				c.dirTest[call] = c.pass.TypesInfo.Uses[identOf(call.Args[0])]
			}
			if k != kindNone {
				c.kinds[call] = k
				hasStop = hasStop || k != kindTempDir
			}
		}
		return true
	})
	if !hasStop {
		return
	}
	c.uses = map[node][]useEdge{}
	c.defs = map[*types.Var][]token.Pos{}
	c.definers = map[node][]*types.Var{}
	c.siblings = map[state][]*types.Var{}
	c.buildGraph(fd)
	c.checkBody(fd.Body)
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if lit, ok := n.(*ast.FuncLit); ok {
			c.checkBody(lit.Body)
		}
		return true
	})
}

func (c *checker) addUse(pos token.Pos, from node, to []node) {
	for _, t := range to {
		edge := useEdge{to: t, pos: pos}
		if !slices.Contains(c.uses[from], edge) {
			c.uses[from] = append(c.uses[from], edge)
		}
	}
}

func (c *checker) buildGraph(fd *ast.FuncDecl) {
	info := c.pass.TypesInfo
	ast.Inspect(fd, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			c.assign(n.Pos(), n.Lhs, n.Rhs)
		case *ast.ValueSpec:
			lhs := make([]ast.Expr, len(n.Names))
			for i, name := range n.Names {
				lhs[i] = name
			}
			c.assign(n.Pos(), lhs, n.Values)
		case *ast.RangeStmt:
			from := c.mentions(n.X)
			for _, e := range []ast.Expr{n.Key, n.Value} {
				if v := c.root(e); v != nil {
					c.addUse(n.Pos(), v, from)
					if identOf(e) != nil {
						c.defs[v] = append(c.defs[v], n.Pos())
					}
				}
			}
		case *ast.SendStmt:
			if v := c.root(n.Chan); v != nil {
				c.addUse(n.Pos(), v, c.mentions(n.Value))
			}
		case *ast.GoStmt:
			// The goroutine uses everything it mentions. A cleanup reaches it
			// through the value it would stop or wait on: the receiver of
			// go srv.Serve(ln), or a channel or WaitGroup the goroutine shares.
			all := c.mentions(n.Call)
			if sel, ok := ast.Unparen(n.Call.Fun).(*ast.SelectorExpr); ok && info.Selections[sel] != nil {
				if v := c.root(sel.X); v != nil {
					c.addUse(n.Pos(), v, all)
				}
			}
			for _, m := range all {
				if v, ok := m.(*types.Var); ok && isSignal(v.Type()) {
					c.addUse(n.Pos(), v, all)
				}
			}
		case *ast.CallExpr:
			if k := c.kinds[n]; k != kindNone {
				// TempDir is a resource, not a component; a helper returning
				// only a string or number, such as one capturing output,
				// consumes its arguments during the call.
				if k != kindHelper || returnsOnlyBasic(info.TypeOf(n)) {
					return true
				}
				var args []node
				for _, a := range n.Args {
					args = append(args, c.mentions(a)...)
				}
				c.addUse(n.Pos(), n, args)
				return true
			}
			sel, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr)
			if !ok || info.Selections[sel] == nil {
				return true
			}
			if v := c.root(sel.X); v != nil {
				// Most method arguments, callbacks included, are consumed by
				// the call. A channel is kept to be read later, and a task
				// handed to a WaitGroup or errgroup runs in the background.
				var args []node
				for _, a := range n.Args {
					if isChan(info.TypeOf(a)) || isSignal(info.TypeOf(sel.X)) {
						args = append(args, c.mentions(a)...)
					}
				}
				c.addUse(n.Pos(), v, args)
			}
		}
		return true
	})
}

func (c *checker) assign(pos token.Pos, lhs, rhs []ast.Expr) {
	if len(rhs) == 0 {
		return
	}
	var multi []*types.Var
	for i, l := range lhs {
		r := rhs[0]
		if len(lhs) == len(rhs) {
			r = rhs[i]
		}
		v := c.root(l)
		if v == nil {
			continue
		}
		from := c.mentions(r)
		c.addUse(pos, v, from)
		if identOf(l) != nil {
			c.defs[v] = append(c.defs[v], pos)
			if call, ok := ast.Unparen(r).(*ast.CallExpr); ok && c.kinds[call] != kindNone {
				c.definers[call] = append(c.definers[call], v)
			}
			if len(lhs) != len(rhs) {
				multi = append(multi, v)
			}
		}
	}
	for _, v := range multi {
		c.siblings[state{v, pos}] = multi
	}
}

func identOf(e ast.Expr) *ast.Ident {
	id, _ := ast.Unparen(e).(*ast.Ident)
	return id
}

// root returns the variable at the base of a selector, index, or dereference chain.
func (c *checker) root(e ast.Expr) *types.Var {
	for {
		switch x := ast.Unparen(e).(type) {
		case *ast.Ident:
			return c.trackedVar(x)
		case *ast.SelectorExpr:
			if _, isPkg := c.pass.TypesInfo.Uses[identOf(x.X)].(*types.PkgName); isPkg {
				return c.trackedVar(x.Sel)
			}
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.UnaryExpr:
			if x.Op != token.AND {
				return nil
			}
			e = x.X
		default:
			return nil
		}
	}
}

func (c *checker) trackedVar(id *ast.Ident) *types.Var {
	obj := c.pass.TypesInfo.ObjectOf(id)
	v, ok := obj.(*types.Var)
	if !ok || v.IsField() || v.Name() == "_" || astutil.IsPackageVar(v) || ignoredType(v.Type()) {
		return nil
	}
	return v
}

// ignoredType reports types that join everything in a test without carrying
// a resource: errors, testing values, contexts and their cancel functions,
// and assertion helpers.
func ignoredType(t types.Type) bool {
	if types.Identical(t, types.Universe.Lookup("error").Type()) {
		return true
	}
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	path := named.Obj().Pkg().Path()
	return path == "testing" || path == "context" || strings.HasPrefix(path, "github.com/stretchr/testify/")
}

// mentions returns the variables and registration calls an expression refers
// to, including inside function literals. Inside an expression of basic type,
// such as server.URL or host(server), only basic values count: a string built
// from a directory path is still that path, but a string read from a server is
// not the server.
func (c *checker) mentions(e ast.Expr) []node {
	var out []node
	add := func(n node) {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	var walk func(n ast.Node, basicOnly, inClosure bool)
	walk = func(n ast.Node, basicOnly, inClosure bool) {
		ast.PreorderStack(n, nil, func(m ast.Node, stack []ast.Node) bool {
			// Closures capture the receiver even when a method returns a scalar.
			if lit, ok := m.(*ast.FuncLit); ok && !inClosure {
				walk(lit.Body, false, true)
				return false
			}
			if x, ok := m.(ast.Expr); ok && m != n && !inClosure && !basicOnly && isBasic(c.pass.TypesInfo.TypeOf(x)) {
				walk(x, true, false)
				return false
			}
			switch x := m.(type) {
			case *ast.Ident:
				if v := c.trackedVar(x); v != nil && (!basicOnly || isBasic(v.Type())) {
					// A constructor gets a copy of a struct argument. Later
					// changes to the original cannot affect that copy.
					if _, ok := v.Type().Underlying().(*types.Struct); ok {
						if len(stack) == 0 {
							add(x)
							break
						}
						if _, arg := stack[len(stack)-1].(*ast.CallExpr); arg {
							add(x)
							break
						}
					}
					add(v)
				}
			case *ast.CallExpr:
				if k := c.kinds[x]; (k == kindTempDir || k == kindHelper) && (!basicOnly || isBasic(c.pass.TypesInfo.TypeOf(x))) {
					add(x)
				}
			}
			return true
		})
	}
	if e != nil {
		walk(e, isBasic(c.pass.TypesInfo.TypeOf(e)), false)
	}
	return out
}

// released returns what a deferred or cleanup call destroys.
func (c *checker) released(call ast.Expr) []node {
	var out []node
	add := func(ns ...node) {
		for _, n := range ns {
			if !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	addFunc := func(e ast.Expr) {
		if id := identOf(e); id != nil {
			if v := c.trackedVar(id); v != nil && isFunc(v.Type()) {
				add(v)
				for _, sibling := range c.siblings[state{v, c.valueAt(v, id.Pos())}] {
					add(sibling)
				}
			}
		}
	}
	addFunc(call)
	visit := func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr: // method value such as t.Cleanup(srv.Close)
			if fn, ok := c.pass.TypesInfo.Uses[x.Sel].(*types.Func); ok && slices.Contains(releaseMethods, fn.Name()) {
				if (fn.Name() == "Remove" || fn.Name() == "RemoveAll") && fn.Signature().Params().Len() != 0 {
					return true // Removing an item does not release the container.
				}
				if v := c.root(x.X); v != nil {
					add(v)
				}
			}
		case *ast.CallExpr:
			if astutil.IsPackageFunc(c.pass, x, "os", "Remove", "RemoveAll") {
				for _, a := range x.Args {
					add(c.mentions(a)...)
				}
				return true
			}
			addFunc(x.Fun)
		}
		return true
	}
	ast.Inspect(call, visit)
	return out
}

func isFunc(t types.Type) bool {
	_, ok := t.Underlying().(*types.Signature)
	return ok
}

// returnsOnlyBasic reports a call result made only of basic values and errors.
func returnsOnlyBasic(t types.Type) bool {
	if t == nil {
		return false
	}
	if tuple, ok := t.(*types.Tuple); ok {
		if tuple.Len() == 0 {
			return false
		}
		for v := range tuple.Variables() {
			if !isBasic(v.Type()) && !types.Identical(v.Type(), types.Universe.Lookup("error").Type()) {
				return false
			}
		}
		return true
	}
	return isBasic(t)
}

func isChan(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Chan)
	return ok
}

// isSignal reports values a cleanup uses to stop or wait for a goroutine.
func isSignal(t types.Type) bool {
	if t == nil {
		return false
	}
	if isChan(t) {
		return true
	}
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	switch named.Obj().Pkg().Path() + "." + named.Obj().Name() {
	case "sync.WaitGroup", "golang.org/x/sync/errgroup.Group":
		return true
	}
	return false
}

func isBasic(t types.Type) bool {
	if t == nil {
		return false
	}
	_, ok := t.Underlying().(*types.Basic)
	return ok
}

func (c *checker) checkBody(body *ast.BlockStmt) {
	var regs, defers, delayed []*registration
	firstDir := map[types.Object]token.Pos{}
	ast.PreorderStack(body, nil, func(n ast.Node, stack []ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.DeferStmt:
			if c.kinds[n.Call] != kindNone {
				return true
			}
			r := &registration{
				pos:      n.Pos(),
				call:     n.Call,
				deferred: true,
				rel:      c.released(n.Call),
				branch:   branches(stack),
			}
			r.read = r.pos
			if _, closure := ast.Unparen(n.Call.Fun).(*ast.FuncLit); closure {
				r.read = body.End()
			}
			defers = append(defers, r)
		case *ast.CallExpr:
			if test := c.dirTest[n]; test != nil && straightLine(stack) {
				if first := firstDir[test]; first == token.NoPos || n.End() < first {
					firstDir[test] = n.End()
				}
			}
			k := c.kinds[n]
			if k != kindNone {
				r := &registration{pos: n.End(), read: n.End(), call: n, kind: k, branch: branches(stack)}
				switch k {
				case kindCleanup:
					if len(n.Args) == 1 {
						if _, closure := ast.Unparen(n.Args[0]).(*ast.FuncLit); closure {
							r.read = body.End()
						}
						r.rel = c.released(n.Args[0])
						// A restore-only callback does not stop a component.
						r.comp = r.rel
						for _, m := range c.mentions(n.Args[0]) {
							if v, ok := m.(*types.Var); ok && isSignal(v.Type()) {
								r.comp = append(r.comp, v)
							}
						}
					}
				case kindTempDir:
					r.rel = []node{n}
					for _, v := range c.definers[n] {
						r.rel = append(r.rel, v)
					}
				case kindHelper:
					r.comp = []node{n}
					for _, v := range c.definers[n] {
						r.comp = append(r.comp, v)
					}
					r.rel = r.comp
				case kindNone:
				}
				// A deferred registration runs at return, after its arguments
				// have already been evaluated at the defer statement.
				if _, ok := stack[len(stack)-1].(*ast.DeferStmt); ok {
					delayed = append(delayed, r)
				} else {
					regs = append(regs, r)
				}
			}
		}
		return true
	})
	slices.SortFunc(regs, func(a, b *registration) int {
		return cmp.Compare(a.pos, b.pos)
	})
	slices.Reverse(delayed)
	regs = append(regs, delayed...)
	// The first TempDir on this test owns removal of the shared parent.
	for i, b := range regs {
		removal := firstDir[c.dirTest[b.call]]
		for _, a := range regs[:i] {
			if b.kind == kindTempDir && removal != token.NoPos && a.pos >= removal {
				break
			}
			if !mutuallyExclusive(a.branch, b.branch) && c.report(a, b) {
				break
			}
		}
	}
	for _, d := range defers {
		if len(d.rel) == 0 {
			continue
		}
		for _, a := range regs {
			if !mutuallyExclusive(a.branch, d.branch) && c.report(a, d) {
				break
			}
		}
	}
}

// branches records the arms enclosing a registration, outermost first.
func branches(stack []ast.Node) []branchStep {
	var path []branchStep
	for i, arm := range stack {
		if i == 0 {
			continue
		}
		parent := stack[i-1]
		if cond, ok := parent.(*ast.IfStmt); ok && (arm == cond.Body || arm == cond.Else) {
			path = append(path, branchStep{parent, arm})
		}
		switch clause := arm.(type) {
		case *ast.CaseClause:
			// Only cases in the same fallthrough chain can run together.
			var first ast.Node
			for _, stmt := range parent.(*ast.BlockStmt).List {
				if first == nil {
					first = stmt
				}
				if stmt == clause {
					break
				}
				if !endsWithFallthrough(stmt.(*ast.CaseClause)) {
					first = nil
				}
			}
			path = append(path, branchStep{parent, first})
		case *ast.CommClause:
			path = append(path, branchStep{parent, arm})
		}
	}
	return path
}

func endsWithFallthrough(cc *ast.CaseClause) bool {
	if len(cc.Body) == 0 {
		return false
	}
	br, ok := cc.Body[len(cc.Body)-1].(*ast.BranchStmt)
	return ok && br.Tok == token.FALLTHROUGH
}

func mutuallyExclusive(a, b []branchStep) bool {
	for i := range min(len(a), len(b)) {
		if a[i].stmt != b[i].stmt {
			return false
		}
		if a[i].arm != b[i].arm {
			return true
		}
	}
	return false
}

// report reports b when it destroys something a's component still uses.
// Callers pass only pairs where b's teardown runs first.
func (c *checker) report(a, b *registration) bool {
	if len(b.rel) == 0 || len(a.comp) == 0 {
		return false
	}
	if a.uses == nil {
		a.uses = make(map[state]node)
		for _, s := range a.comp {
			if v, ok := s.(*types.Var); ok && (isBasic(v.Type()) || isFunc(v.Type())) {
				continue // A path, count or function value is not a running component.
			}
			c.reach(a, s)
		}
	}
	for _, r := range b.rel {
		if slices.Contains(a.comp, r) {
			continue
		}
		if user := a.uses[state{r, c.valueAt(r, b.read)}]; user != nil && !slices.Contains(b.rel, user) {
			c.pass.Reportf(b.call.Pos(), "%s", c.message(a, b, user, r))
			return true
		}
	}
	return false
}

// valueAt returns the position of the last whole assignment to n at or
// before pos, which identifies the value n holds there. Registration calls
// have one value.
func (c *checker) valueAt(n node, pos token.Pos) token.Pos {
	v, ok := n.(*types.Var)
	if !ok {
		return token.NoPos
	}
	var last token.Pos
	for _, d := range c.defs[v] {
		if d <= pos {
			last = max(last, d)
		}
	}
	return last
}

type state struct {
	n     node
	value token.Pos
}

// reach records the values start, as it is when read, uses directly or
// transitively. A use recorded for one value of a variable does not carry
// over to a value assigned later: a test that reopens a database into the
// same variable hands its engine the old one, and closes the new one.
func (c *checker) reach(a *registration, start node) {
	stack := []state{{start, c.valueAt(start, a.read)}}
	for len(stack) > 0 {
		it := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		var copiedAt token.Pos
		if id, ok := it.n.(*ast.Ident); ok {
			copiedAt = id.Pos()
			it.n = c.trackedVar(id)
			it.value = c.valueAt(it.n, copiedAt)
		}
		for _, e := range c.uses[it.n] {
			if copiedAt != token.NoPos && e.pos > copiedAt {
				continue
			}
			if c.valueAt(it.n, e.pos) != it.value {
				continue
			}
			// Right-hand sides read the values before the assignment, even
			// when a path is rebuilt from itself or two variables are swapped.
			st := state{e.to, c.valueAt(e.to, e.pos-1)}
			if a.uses[st] == nil {
				a.uses[st] = start
				stack = append(stack, st)
			}
		}
	}
}

func (c *checker) message(a, b *registration, user, res node) string {
	line := c.pass.Fset.Position(a.call.Pos()).Line
	where := fmt.Sprintf("the cleanup registered at line %d", line)
	userName := c.name(user)
	switch {
	case b.deferred:
		return fmt.Sprintf("defer releases %s before %s stops %s, which uses it; release it in a t.Cleanup registered before line %d", c.name(res), where, userName, line)
	case b.kind == kindTempDir:
		return fmt.Sprintf("t.TempDir is called after %s for %s, so Go removes the directory while %s still uses it; call t.TempDir before line %d", where, userName, userName, line)
	case b.kind == kindHelper:
		return fmt.Sprintf("%s registers a cleanup that runs before %s stops %s, which uses %s; call it before line %d", c.calleeName(b.call), where, userName, c.name(res), line)
	default:
		return fmt.Sprintf("this cleanup releases %s before %s stops %s, which uses it; register it before line %d", c.name(res), where, userName, line)
	}
}

func (c *checker) name(n node) string {
	switch n := n.(type) {
	case *types.Var:
		return n.Name()
	case *ast.CallExpr:
		if vs := c.definers[n]; len(vs) > 0 {
			return vs[0].Name()
		}
		return c.calleeName(n)
	}
	return "it"
}

func (c *checker) calleeName(call *ast.CallExpr) string {
	if fn, ok := typeutil.Callee(c.pass.TypesInfo, call).(*types.Func); ok {
		return fn.Name() + "()"
	}
	return "the call"
}
