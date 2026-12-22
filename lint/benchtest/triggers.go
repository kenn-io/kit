package benchtest

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"slices"

	"go.kenn.io/kit/lint/internal/astutil"
)

// trigger is a set of constructs that a diagnostic needs somewhere in the code
// a test reaches. Walking a test is expensive, because loops and callbacks are
// walked until their state settles, so tests that cannot be reported are
// skipped. A trigger may be set for code that is never reported, but every
// construct that can lead to a report must set one.
type trigger uint16

const (
	// triggerReport is a construct reported on its own: a memory probe, a
	// large loop, or a large SQL generator.
	triggerReport trigger = 1 << iota
	triggerNow
	triggerSince
	triggerSub
	// triggerCompare is an ordering operator or a testify comparison.
	triggerCompare
	triggerEnv
	// triggerScaleEnv is an environment read whose name sounds like scale.
	triggerScaleEnv
	triggerSkip
	// triggerNoExit is a helper that may never return. Whether its body was
	// walked before changes the state after a call to it, so a test that
	// reaches one is not skipped.
	triggerNoExit
)

func (t trigger) has(want trigger) bool { return t&want == want }

// reportable reports whether the test can produce a diagnostic when it reaches t.
func (t trigger) reportable(test string) bool {
	if t&(triggerReport|triggerNoExit) != 0 {
		return true
	}
	clock := t.has(triggerSince) || t.has(triggerNow|triggerSub)
	env := t.has(triggerEnv | triggerSkip)
	return clock && t.has(triggerCompare) || env && t.has(triggerScaleEnv) ||
		(clock || env) && isScaleDrillName(test)
}

// declTriggers holds the triggers written in one function.
type declTriggers struct {
	decl     *ast.FuncDecl
	found    trigger
	helpers  []*declTriggers // helpers the function names
	scanned  bool
	searched int // the last search that reached the function
}

func (p *pkgContext) triggersOf(decl *ast.FuncDecl) *declTriggers {
	d := p.triggers[decl]
	if d == nil {
		d = &declTriggers{decl: decl}
		p.triggers[decl] = d
	}
	return d
}

// canReport reports whether walking the test can produce a diagnostic. The
// walk enters only code written in the test and in the helpers that such code
// names, so those are the functions searched.
func (p *pkgContext) canReport(test *ast.FuncDecl) bool {
	p.searches++
	var all trigger
	root := p.triggersOf(test)
	root.searched = p.searches
	queue := []*declTriggers{root}
	for len(queue) > 0 {
		d := queue[len(queue)-1]
		queue = queue[:len(queue)-1]
		if !d.scanned {
			p.scan(d)
		}
		found := d.found
		if d == root {
			found &^= triggerNoExit // only a call to a helper matters
		}
		if all|found != all {
			all |= found
			if all.reportable(test.Name.Name) {
				return true
			}
		}
		for _, helper := range d.helpers {
			if helper.searched != p.searches {
				helper.searched = p.searches
				queue = append(queue, helper)
			}
		}
	}
	return false
}

// minSQLGenerator is shorter than any string that largeSQLGeneratorBound
// reports, which contains generate_series or WITH RECURSIVE.
const minSQLGenerator = len("with recursive")

var scanNodes = []ast.Node{
	(*ast.Ident)(nil), (*ast.BasicLit)(nil), (*ast.BinaryExpr)(nil), (*ast.ForStmt)(nil),
	(*ast.RangeStmt)(nil), (*ast.SelectStmt)(nil), (*ast.BranchStmt)(nil),
}

func (p *pkgContext) scan(d *declTriggers) {
	d.scanned = true
	info := p.pass.TypesInfo
	checkSQL := func(value constant.Value) {
		if value == nil || value.Kind() != constant.String {
			return
		}
		if _, _, ok := largeSQLGeneratorBound(constant.StringVal(value)); ok {
			d.found |= triggerReport
		}
	}
	calls := false // calls need a closer look
	for c := range p.cursors[d.decl].Preorder(scanNodes...) {
		switch n := c.Node().(type) {
		case *ast.Ident:
			switch obj := info.Uses[n].(type) {
			case *types.Func:
				if helper := p.helpers[obj]; helper != nil {
					if h := p.triggersOf(helper); !slices.Contains(d.helpers, h) {
						d.helpers = append(d.helpers, h)
					}
				} else if obj.Pkg() != nil {
					found := funcTrigger(obj)
					d.found |= found
					calls = calls || found == triggerEnv || isMemProbe(obj)
				}
			case *types.Const:
				checkSQL(obj.Val())
			}
		// Constant strings come from literals, named constants, and their
		// concatenation. A conversion has the value of its operand.
		case *ast.BasicLit:
			if n.Kind == token.STRING && len(n.Value) >= minSQLGenerator {
				checkSQL(info.Types[n].Value)
			}
		case *ast.BinaryExpr:
			if n.Op == token.ADD {
				checkSQL(info.Types[n].Value)
			} else if isOrderOp(n.Op) {
				d.found |= triggerCompare
			}
		case *ast.ForStmt:
			if p.mayBeLargeLoop(d.decl, n) {
				d.found |= triggerReport
			}
			if (n.Cond == nil || isConstTrue(p.pass, n.Cond)) && !hasReturn(n.Body) {
				d.found |= triggerNoExit
			}
		case *ast.RangeStmt:
			if bound, ok := p.anyFuncOrigins(d.decl).resolveInt64(n.X, nil); ok && bound >= largeLoopBound && !isByteOrSizeLoop(p.pass, n.X, bound, n.Body) {
				d.found |= triggerReport
			}
		case *ast.SelectStmt:
			if len(n.Body.List) == 0 {
				d.found |= triggerNoExit
			}
		case *ast.BranchStmt:
			if n.Tok == token.GOTO {
				d.found |= triggerNoExit
			}
		}
	}
	if !calls {
		return
	}
	ast.Inspect(d.decl.Body, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			checkMemProbe(p.pass, call, false, func(token.Pos, string, ...any) { d.found |= triggerReport })
			if astutil.IsPackageFunc(p.pass, call, "os", "Getenv", "LookupEnv") {
				if name, ok := constantString(p.pass, astutil.ArgAt(call, 0)); ok && isScaleEnvVarName(name) {
					d.found |= triggerScaleEnv
				}
			}
		}
		return true
	})
}

// anyFuncOrigins resolves integers without checking which function literal
// reads them. That depends on the caller, which is not known here, and only
// adds values that can be resolved.
func (p *pkgContext) anyFuncOrigins(decl *ast.FuncDecl) *funcOrigins {
	o := *p.declOrigins(decl)
	o.anyFunc = true
	return &o
}

func (p *pkgContext) mayBeLargeLoop(decl *ast.FuncDecl, loop *ast.ForStmt) bool {
	bound, value, iters, ok := constantForLoopIterations(p.pass, loop, p.anyFuncOrigins(decl), nil)
	return ok && iters >= largeLoopBound && !isByteOrSizeLoop(p.pass, bound, value, loop.Body)
}

func hasReturn(body *ast.BlockStmt) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			found = true
		}
		return !found
	})
	return found
}

func funcTrigger(fn *types.Func) trigger {
	switch fn.Pkg().Path() {
	case "time":
		switch fn.Name() {
		case "Now":
			return triggerNow
		case "Since":
			return triggerSince
		case "Sub":
			return triggerSub
		}
	case "os":
		switch fn.Name() {
		case "Getenv", "LookupEnv":
			return triggerEnv
		}
	case "testing":
		switch fn.Name() {
		case "Skip", "Skipf", "SkipNow":
			return triggerSkip
		}
	case "github.com/stretchr/testify/assert", "github.com/stretchr/testify/require":
		if slices.Contains(testifyOrderFuncs, fn.Name()) {
			return triggerCompare
		}
	}
	return 0
}
