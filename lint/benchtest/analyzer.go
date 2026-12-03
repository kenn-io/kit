// Package benchtest reports benchmarks, memory probes, env-gated scale drills,
// and large-N seeding loops smuggled into Test functions.
//
// Performance and allocation measurements belong in func Benchmark* (run with
// -bench and -benchmem), where the Go testing harness controls iteration counts,
// warmup, and reporting. Putting them in func Test* slows down `go test ./...`
// and flakes on loaded CI runners.
//
// Only func Test*(t *testing.T) functions in *_test.go files are checked.
// testing/synctest bubbles exempt only wall-clock duration checks (fake clock
// makes elapsed-time assertions deterministic, while memory probes, env-gated
// drills, and large-N loops or SQL generators still use real process-global
// memory and CPU). Benchmark*, Fuzz*, Example*, TestMain, and standalone
// helper functions are not reported.
package benchtest

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"

	"go.kenn.io/kit/lint/internal/astutil"
	"go.kenn.io/kit/lint/internal/bubble"
	"go.kenn.io/kit/lint/internal/sqlmask"
)

// Analyzer reports benchmark-like patterns inside func Test* in *_test.go files.
var Analyzer = &analysis.Analyzer{
	Name:     "benchtest",
	Doc:      "reports wall-clock duration comparisons, memory probes, scale drills, and large-N seeding loops inside Test functions",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      run,
}

const (
	largeLoopBound int64 = 1000
	// maxUncheckedPowerOfTwo caps bare power-of-two / bit-shift bounds exempted
	// as buffer/page sizes when the loop body does not visibly write bytes.
	maxUncheckedPowerOfTwo int64 = 65536
)

var (
	generateSeriesRE = regexp.MustCompile(`(?i)\bgenerate_series\s*\(\s*([0-9_]+)\s*,\s*([0-9_]+)(?:\s*,\s*([0-9_]+))?\s*\)`)
	withRecursiveRE  = regexp.MustCompile(`(?i)\bwith\s+recursive\b`)
	unionSplitRE     = regexp.MustCompile(`(?i)\bunion(?:\s+all)?\b`)
	recursiveSeedRE  = regexp.MustCompile(`(?i)(?:values\s*\(\s*|select\s+)([0-9_]+)(?:\s+(?:as\s+)?[a-z_][a-z0-9_]*)?\s*(?:,|\)|$)`)
	// recursiveStepColPlusRE and recursiveStepPlusColRE match a linear positive
	// additive step (`col + N` or `N + col`) as the first projected column in
	// the recursive member, excluding multiplicative or compound expressions.
	recursiveStepColPlusRE = regexp.MustCompile(`(?i)(?:values\s*\(\s*|\bselect\s+)(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)\s*\+\s*([0-9_]+)(?:\s+(?:as\s+)?[a-z_][a-z0-9_]*)?\s*(?:,|\)|\bfrom\b|$)`)
	recursiveStepPlusColRE = regexp.MustCompile(`(?i)(?:values\s*\(\s*|\bselect\s+)([0-9_]+)\s*\+\s*(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)(?:\s+(?:as\s+)?[a-z_][a-z0-9_]*)?\s*(?:,|\)|\bfrom\b|$)`)
	recursiveWhereClauseRE = regexp.MustCompile(`(?i)\bwhere\b([^;)]*)`)
	recursiveOrSplitRE     = regexp.MustCompile(`(?i)\bor\b`)
	// recursiveWhereBoundRE matches standalone numeric literal upper bounds on a
	// column, rejecting compound arithmetic bounds such as `x < 1000 / 100`.
	recursiveWhereBoundRE = regexp.MustCompile(`(?i)\b(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)\s*(<=|<)\s*([0-9_]+)(?:\s*(?:$|\)|\b(?:and|or|limit|order|group|having|union|offset|fetch)\b))`)
	recursiveLimitRE      = regexp.MustCompile(`(?i)\blimit\s+([0-9_]+)`)
)

func run(pass *analysis.Pass) (any, error) {
	if !slices.ContainsFunc(pass.Files, func(f *ast.File) bool { return astutil.IsTestFile(pass, f) }) {
		return nil, nil
	}
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	inBubble := bubble.Checker(pass, insp)

	insp.Preorder([]ast.Node{(*ast.FuncDecl)(nil)}, func(n ast.Node) {
		fn := n.(*ast.FuncDecl)
		if !astutil.IsTestFile(pass, fn) || !isTestFunc(pass, fn) || fn.Body == nil {
			return
		}
		checkTestFunc(pass, fn, inBubble)
	})
	return nil, nil
}

type deferredClosure struct {
	lit   *ast.FuncLit
	stack []ast.Node
}

type uncalledClosure struct {
	lit      *ast.FuncLit
	defState *wallState
	stack    []ast.Node
}

type loopControl struct {
	continueState *wallState
	breakState    *wallState
	hasBreak      bool
}

type funcChecker struct {
	pass              *analysis.Pass
	fnBody            *ast.BlockStmt
	inBubble          func(ast.Node) bool
	origins           *funcOrigins
	reportedSQLConsts map[*types.Const]bool
	reportedPos       map[token.Pos]bool
	hasEnvSkip        bool
	hasTimedMeasure   bool
	reporting         bool
	stack             []ast.Node
	loopStack         []*loopControl
	closureLits       map[types.Object]*ast.FuncLit
	invokedClosures   map[*ast.FuncLit]bool
	activeClosures    map[*ast.FuncLit]bool
	uncalledClosures  []uncalledClosure
	deferred          []deferredClosure
}

func checkTestFunc(pass *analysis.Pass, fn *ast.FuncDecl, inBubble func(ast.Node) bool) {
	fc := &funcChecker{
		pass:              pass,
		fnBody:            fn.Body,
		inBubble:          inBubble,
		origins:           collectFuncOrigins(pass, fn.Body),
		reportedSQLConsts: map[*types.Const]bool{},
		reportedPos:       map[token.Pos]bool{},
		reporting:         true,
		closureLits:       map[types.Object]*ast.FuncLit{},
		invokedClosures:   map[*ast.FuncLit]bool{},
		activeClosures:    map[*ast.FuncLit]bool{},
	}
	state := newWallState()
	fc.walkBlock(fn.Body, state)

	// Run deferred closures in LIFO order against the function exit state.
	for _, d := range slices.Backward(fc.deferred) {
		fc.invokeClosure(d.lit, d.stack, state, true)
	}
	// Check any closure literal that was never directly invoked in fn.Body
	// against the union of its definition-site state and final state.
	for _, u := range fc.uncalledClosures {
		if fc.invokedClosures[u.lit] {
			continue
		}
		merged := u.defState.clone()
		merged.mergeFrom(state)
		fc.invokeClosure(u.lit, u.stack, merged, false)
	}

	// Rule 3: env-gated or timed scale/perf/stress/soak/drill Test* functions.
	if isScaleDrillName(fn.Name.Name) {
		switch {
		case fc.hasEnvSkip:
			pass.Reportf(fn.Name.Pos(), "%s looks like an env-gated scale or performance drill in a Test function; move it to func Benchmark*", fn.Name.Name)
		case fc.hasTimedMeasure:
			pass.Reportf(fn.Name.Pos(), "%s measures wall-clock duration in a scale or performance Test function; move it to func Benchmark*", fn.Name.Name)
		}
	}
}

func (fc *funcChecker) reportf(pos token.Pos, format string, args ...any) {
	if !fc.reporting || fc.reportedPos[pos] {
		return
	}
	fc.reportedPos[pos] = true
	fc.pass.Reportf(pos, format, args...)
}

type wallState struct {
	wallTime map[types.Object]bool
	wallDur  map[types.Object]bool
}

func newWallState() *wallState {
	return &wallState{
		wallTime: map[types.Object]bool{},
		wallDur:  map[types.Object]bool{},
	}
}

func (w *wallState) clone() *wallState {
	return &wallState{
		wallTime: maps.Clone(w.wallTime),
		wallDur:  maps.Clone(w.wallDur),
	}
}

func (w *wallState) mergeFrom(other *wallState) bool {
	changed := false
	for obj := range other.wallTime {
		if !w.wallTime[obj] {
			w.wallTime[obj] = true
			changed = true
		}
	}
	for obj := range other.wallDur {
		if !w.wallDur[obj] {
			w.wallDur[obj] = true
			changed = true
		}
	}
	return changed
}

func (w *wallState) setFrom(other *wallState) {
	w.wallTime = other.wallTime
	w.wallDur = other.wallDur
}

func (fc *funcChecker) push(n ast.Node) {
	fc.stack = append(fc.stack, n)
}

func (fc *funcChecker) pop() {
	fc.stack = fc.stack[:len(fc.stack)-1]
}

func (fc *funcChecker) walkBlock(blk *ast.BlockStmt, state *wallState) {
	if blk == nil {
		return
	}
	fc.push(blk)
	for _, stmt := range blk.List {
		fc.walkStmt(stmt, state)
	}
	fc.pop()
}

func (fc *funcChecker) walkStmt(stmt ast.Stmt, state *wallState) {
	if stmt == nil {
		return
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		fc.walkBlock(s, state)

	case *ast.DeclStmt:
		fc.push(s)
		if gd, ok := s.Decl.(*ast.GenDecl); ok {
			fc.push(gd)
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				fc.push(vs)
				for _, val := range vs.Values {
					fc.walkExpr(val, state)
				}
				fc.applyValueSpec(vs, state)
				fc.pop()
			}
			fc.pop()
		}
		fc.pop()

	case *ast.AssignStmt:
		fc.push(s)
		for _, lhs := range s.Lhs {
			fc.walkAssignLHS(lhs, state)
		}
		for _, rhs := range s.Rhs {
			fc.walkExpr(rhs, state)
		}
		fc.applyAssign(s, state)
		fc.pop()

	case *ast.IfStmt:
		fc.push(s)
		if fc.reporting && fc.origins.isEnvGatedSkip(s) {
			fc.hasEnvSkip = true
		}
		fc.walkStmt(s.Init, state)
		fc.walkExpr(s.Cond, state)
		thenState := state.clone()
		fc.walkBlock(s.Body, thenState)
		elseState := state.clone()
		if s.Else != nil {
			fc.walkStmt(s.Else, elseState)
		}
		thenState.mergeFrom(elseState)
		state.setFrom(thenState)
		fc.pop()

	case *ast.ForStmt:
		fc.push(s)
		if fc.reporting {
			if boundExpr, iters, ok := constantForLoopIterations(fc.pass, s, fc.origins); ok && iters >= largeLoopBound {
				if !isByteOrSizeLoop(fc.pass, boundExpr, iters, s.Body) {
					fc.reportf(s.Pos(), "loop runs %d iterations in a Test function; use injectable small page/batch sizes in Test* or move to func Benchmark*", iters)
				}
			}
		}
		fc.walkStmt(s.Init, state)
		fc.walkLoop(s.Cond == nil, func(st *wallState) {
			fc.walkExpr(s.Cond, st)
			fc.walkBlock(s.Body, st)
			fc.walkStmt(s.Post, st)
		}, state)
		fc.pop()

	case *ast.RangeStmt:
		fc.push(s)
		if fc.reporting {
			if bound, ok := fc.origins.resolveInt64(s.X); ok && bound >= largeLoopBound {
				if !isByteOrSizeLoop(fc.pass, s.X, bound, s.Body) {
					fc.reportf(s.Pos(), "range over %d in a Test function; use injectable small page/batch sizes in Test* or move to func Benchmark*", bound)
				}
			}
		}
		fc.walkExpr(s.X, state)
		fc.walkLoop(false, func(st *wallState) {
			fc.clearIdent(s.Key, st)
			fc.clearIdent(s.Value, st)
			fc.walkBlock(s.Body, st)
		}, state)
		fc.pop()

	case *ast.SwitchStmt:
		fc.push(s)
		fc.walkStmt(s.Init, state)
		fc.walkExpr(s.Tag, state)
		fc.walkCaseList(s.Body, state)
		fc.pop()

	case *ast.TypeSwitchStmt:
		fc.push(s)
		fc.walkStmt(s.Init, state)
		fc.walkStmt(s.Assign, state)
		fc.walkCaseList(s.Body, state)
		fc.pop()

	case *ast.SelectStmt:
		fc.push(s)
		fc.walkCommList(s.Body, state)
		fc.pop()

	case *ast.LabeledStmt:
		fc.push(s)
		fc.walkStmt(s.Stmt, state)
		fc.pop()

	case *ast.ExprStmt:
		fc.push(s)
		fc.walkExpr(s.X, state)
		fc.pop()

	case *ast.GoStmt:
		fc.push(s)
		fc.walkDeferredOrGoCall(s.Call, state, false)
		fc.pop()

	case *ast.DeferStmt:
		fc.push(s)
		fc.walkDeferredOrGoCall(s.Call, state, true)
		fc.pop()

	case *ast.ReturnStmt:
		fc.push(s)
		for _, res := range s.Results {
			fc.walkExpr(res, state)
		}
		fc.pop()

	case *ast.SendStmt:
		fc.push(s)
		fc.walkExpr(s.Chan, state)
		fc.walkExpr(s.Value, state)
		fc.pop()

	case *ast.IncDecStmt:
		fc.push(s)
		fc.walkExpr(s.X, state)
		fc.pop()

	case *ast.BranchStmt:
		if len(fc.loopStack) > 0 {
			lc := fc.loopStack[len(fc.loopStack)-1]
			switch s.Tok {
			case token.CONTINUE:
				lc.continueState.mergeFrom(state)
			case token.BREAK:
				lc.breakState.mergeFrom(state)
				lc.hasBreak = true
			default:
			}
		}
	}
}

// walkLoop computes a statement-order fixed point for loop-carried wall-clock
// origins (honoring overwrites inside the loop body), checks the loop once,
// and merges entry state into outgoing state whenever the loop can execute
// zero times.
func (fc *funcChecker) walkLoop(infinite bool, runIter func(*wallState), state *wallState) {
	entryState := state.clone()
	loopEntry := state.clone()

	savedReporting := fc.reporting
	fc.reporting = false
	for {
		lc := &loopControl{
			continueState: newWallState(),
			breakState:    newWallState(),
		}
		fc.loopStack = append(fc.loopStack, lc)
		iterState := loopEntry.clone()
		runIter(iterState)
		fc.loopStack = fc.loopStack[:len(fc.loopStack)-1]

		changed := loopEntry.mergeFrom(iterState)
		if loopEntry.mergeFrom(lc.continueState) {
			changed = true
		}
		if !changed {
			break
		}
	}
	fc.reporting = savedReporting

	lc := &loopControl{
		continueState: newWallState(),
		breakState:    newWallState(),
	}
	fc.loopStack = append(fc.loopStack, lc)
	checkedState := loopEntry.clone()
	runIter(checkedState)
	fc.loopStack = fc.loopStack[:len(fc.loopStack)-1]

	out := newWallState()
	if infinite && lc.hasBreak {
		out.mergeFrom(lc.breakState)
	} else {
		if !infinite {
			out.mergeFrom(entryState)
		}
		out.mergeFrom(checkedState)
		if lc.hasBreak {
			out.mergeFrom(lc.breakState)
		}
	}
	state.setFrom(out)
}

func (fc *funcChecker) walkDeferredOrGoCall(call *ast.CallExpr, state *wallState, isDefer bool) {
	if call == nil {
		return
	}
	fc.push(call)
	if fc.reporting {
		checkMemProbe(fc.pass, call, fc.reportf)
	}
	// Call arguments are evaluated immediately at the defer/go statement.
	for _, arg := range call.Args {
		fc.walkExpr(arg, state)
	}
	var lit *ast.FuncLit
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.FuncLit:
		lit = fun
	case *ast.Ident:
		if obj := fc.pass.TypesInfo.ObjectOf(fun); obj != nil {
			lit = fc.closureLits[obj]
		}
	default:
		fc.walkExpr(call.Fun, state)
	}
	if lit != nil {
		if isDefer {
			if fc.reporting {
				fc.deferred = append(fc.deferred, deferredClosure{
					lit:   lit,
					stack: slices.Clone(fc.stack),
				})
			}
		} else {
			// A goroutine runs asynchronously; check it against current state
			// without letting its writes mutate the caller's sequential state.
			fc.invokeClosure(lit, fc.stack, state, false)
		}
	}
	fc.pop()
}

func (fc *funcChecker) walkCaseList(body *ast.BlockStmt, state *wallState) {
	if body == nil {
		return
	}
	fc.push(body)
	merged := newWallState()
	hasDefault := false
	for _, stmt := range body.List {
		cc, ok := stmt.(*ast.CaseClause)
		if !ok {
			continue
		}
		fc.push(cc)
		if cc.List == nil {
			hasDefault = true
		}
		for _, expr := range cc.List {
			fc.walkExpr(expr, state)
		}
		branch := state.clone()
		for _, bs := range cc.Body {
			fc.walkStmt(bs, branch)
		}
		merged.mergeFrom(branch)
		fc.pop()
	}
	if !hasDefault {
		merged.mergeFrom(state)
	}
	state.setFrom(merged)
	fc.pop()
}

func (fc *funcChecker) walkCommList(body *ast.BlockStmt, state *wallState) {
	if body == nil {
		return
	}
	fc.push(body)
	merged := newWallState()
	for _, stmt := range body.List {
		cc, ok := stmt.(*ast.CommClause)
		if !ok {
			continue
		}
		fc.push(cc)
		branch := state.clone()
		fc.walkStmt(cc.Comm, branch)
		for _, bs := range cc.Body {
			fc.walkStmt(bs, branch)
		}
		merged.mergeFrom(branch)
		fc.pop()
	}
	if len(body.List) > 0 {
		state.setFrom(merged)
	}
	fc.pop()
}

func (fc *funcChecker) walkAssignLHS(lhs ast.Expr, state *wallState) {
	if _, ok := ast.Unparen(lhs).(*ast.Ident); ok {
		return
	}
	fc.walkExpr(lhs, state)
}

func (fc *funcChecker) invokeClosure(lit *ast.FuncLit, callStack []ast.Node, state *wallState, applyResult bool) {
	if lit == nil || fc.activeClosures[lit] {
		return
	}
	fc.activeClosures[lit] = true
	if fc.reporting {
		fc.invokedClosures[lit] = true
	}
	savedStack := fc.stack
	fc.stack = append(slices.Clone(callStack), lit)
	litState := state.clone()
	fc.walkBlock(lit.Body, litState)
	fc.stack = savedStack
	delete(fc.activeClosures, lit)
	if applyResult {
		state.setFrom(litState)
	}
}

func (fc *funcChecker) walkExpr(expr ast.Expr, state *wallState) {
	if expr == nil {
		return
	}
	parent := parentNode(fc.stack)
	fc.push(expr)

	switch e := expr.(type) {
	case *ast.CallExpr:
		if fc.reporting {
			checkMemProbe(fc.pass, e, fc.reportf)
		}
		if fc.reporting && !fc.inBubble(e) {
			if (astutil.IsPackageFunc(fc.pass, e, "time", "Since") || fc.isWallSubCall(e, state)) && !inPollingLoopExpr(fc.pass, fc.stack) {
				fc.hasTimedMeasure = true
			}
			if !inTestifyPollingCallback(fc.pass, fc.stack) {
				fc.checkTestifyDurationCompare(e, state)
			}
		}
		// Handle direct synchronous calls to function literals or tracked closure variables.
		isSyncCallbackCall := astutil.IsPackageFunc(fc.pass, e, "testing/synctest", "Test", "Run") ||
			isTestingMethod(fc.pass, e, "Run")
		isPollingCallbackCall := astutil.IsTestifyFunc(fc.pass, e, astutil.TestifyPollingFuncs...)

		switch fun := ast.Unparen(e.Fun).(type) {
		case *ast.FuncLit:
			for _, arg := range e.Args {
				fc.walkExpr(arg, state)
			}
			fc.invokeClosure(fun, fc.stack, state, true)
		default:
			fc.walkExpr(e.Fun, state)
			var calledLit *ast.FuncLit
			if id, ok := fun.(*ast.Ident); ok {
				if obj := fc.pass.TypesInfo.ObjectOf(id); obj != nil {
					calledLit = fc.closureLits[obj]
				}
			}
			for _, arg := range e.Args {
				if isSyncCallbackCall {
					switch a := ast.Unparen(arg).(type) {
					case *ast.FuncLit:
						fc.invokeClosure(a, fc.stack, state, true)
						continue
					case *ast.Ident:
						if obj := fc.pass.TypesInfo.ObjectOf(a); obj != nil {
							if lit := fc.closureLits[obj]; lit != nil {
								fc.invokeClosure(lit, fc.stack, state, true)
								continue
							}
						}
					}
				} else if isPollingCallbackCall {
					switch a := ast.Unparen(arg).(type) {
					case *ast.FuncLit:
						litState := state.clone()
						fc.invokeClosure(a, fc.stack, litState, true)
						state.mergeFrom(litState)
						continue
					case *ast.Ident:
						if obj := fc.pass.TypesInfo.ObjectOf(a); obj != nil {
							if lit := fc.closureLits[obj]; lit != nil {
								litState := state.clone()
								fc.invokeClosure(lit, fc.stack, litState, true)
								state.mergeFrom(litState)
								continue
							}
						}
					}
				}
				fc.walkExpr(arg, state)
			}
			if calledLit != nil {
				fc.invokeClosure(calledLit, fc.stack, state, true)
			}
		}

	case *ast.BinaryExpr:
		if fc.reporting && !fc.inBubble(e) && isOrderOp(e.Op) && (fc.isWallDur(e.X, state) || fc.isWallDur(e.Y, state)) {
			if !inPollingLoopExpr(fc.pass, fc.stack) {
				fc.reportf(e.Pos(), "wall-clock duration comparison in Test function makes the test timing-dependent; move timing measurements to func Benchmark* or run under testing/synctest")
			}
		}
		fc.walkExpr(e.X, state)
		fc.walkExpr(e.Y, state)

	case *ast.FuncLit:
		// Non-immediately-invoked closure literal (e.g., assigned to a variable
		// or passed to a helper). Do not apply its writes at the definition site;
		// check it at its invocation site(s), or at function end if never invoked.
		if fc.reporting {
			fc.uncalledClosures = append(fc.uncalledClosures, uncalledClosure{
				lit:      e,
				defState: state.clone(),
				stack:    slices.Clone(fc.stack[:len(fc.stack)-1]),
			})
		}

	case *ast.ParenExpr:
		fc.walkExpr(e.X, state)
	case *ast.UnaryExpr:
		fc.walkExpr(e.X, state)
	case *ast.StarExpr:
		fc.walkExpr(e.X, state)
	case *ast.SelectorExpr:
		fc.walkExpr(e.X, state)
	case *ast.IndexExpr:
		fc.walkExpr(e.X, state)
		fc.walkExpr(e.Index, state)
	case *ast.IndexListExpr:
		fc.walkExpr(e.X, state)
		for _, idx := range e.Indices {
			fc.walkExpr(idx, state)
		}
	case *ast.SliceExpr:
		fc.walkExpr(e.X, state)
		fc.walkExpr(e.Low, state)
		fc.walkExpr(e.High, state)
		fc.walkExpr(e.Max, state)
	case *ast.TypeAssertExpr:
		fc.walkExpr(e.X, state)
	case *ast.CompositeLit:
		for _, elt := range e.Elts {
			fc.walkExpr(elt, state)
		}
	case *ast.KeyValueExpr:
		fc.walkExpr(e.Key, state)
		fc.walkExpr(e.Value, state)
	case *ast.Ellipsis:
		fc.walkExpr(e.Elt, state)
	}

	// Rule 4b: SQL string literals / maximal constant string expressions.
	if fc.reporting {
		checkSQLGenerator(fc.pass, fc.fnBody, expr, parent, fc.reportedSQLConsts, fc.reportf)
	}

	fc.pop()
}

func (fc *funcChecker) applyValueSpec(vs *ast.ValueSpec, state *wallState) {
	if len(vs.Values) == 0 {
		for _, id := range vs.Names {
			fc.clearIdent(id, state)
		}
		return
	}
	if len(vs.Names) != len(vs.Values) {
		return
	}
	objs := make([]types.Object, len(vs.Names))
	for i, id := range vs.Names {
		if id.Name != "_" {
			objs[i] = fc.pass.TypesInfo.Defs[id]
		}
	}
	fc.applyParallel(objs, vs.Values, state)
}

func (fc *funcChecker) applyAssign(s *ast.AssignStmt, state *wallState) {
	if s.Tok != token.ASSIGN && s.Tok != token.DEFINE {
		// Compound assignments like `d += time.Second` preserve existing wallDur
		// or taint LHS if RHS is wallDur.
		if len(s.Lhs) == 1 && len(s.Rhs) == 1 {
			if obj := fc.identObj(s.Lhs[0]); obj != nil && fc.isWallDur(s.Rhs[0], state) {
				state.wallDur[obj] = true
			}
		}
		return
	}
	if len(s.Rhs) == 1 && len(s.Lhs) > 1 {
		wt := fc.isWallTime(s.Rhs[0], state)
		wd := fc.isWallDur(s.Rhs[0], state)
		for _, lhs := range s.Lhs {
			if obj := fc.identObj(lhs); obj != nil {
				delete(fc.closureLits, obj)
				setWallOrigin(state, obj, wt, wd)
			}
		}
		return
	}
	if len(s.Lhs) != len(s.Rhs) {
		return
	}
	objs := make([]types.Object, len(s.Lhs))
	for i, lhs := range s.Lhs {
		objs[i] = fc.identObj(lhs)
	}
	fc.applyParallel(objs, s.Rhs, state)
}

func (fc *funcChecker) applyParallel(objs []types.Object, rhs []ast.Expr, state *wallState) {
	type update struct {
		obj types.Object
		wt  bool
		wd  bool
		lit *ast.FuncLit
	}
	updates := make([]update, 0, len(objs))
	for i, obj := range objs {
		if obj == nil {
			continue
		}
		lit, _ := ast.Unparen(rhs[i]).(*ast.FuncLit)
		updates = append(updates, update{
			obj: obj,
			wt:  fc.isWallTime(rhs[i], state),
			wd:  fc.isWallDur(rhs[i], state),
			lit: lit,
		})
	}
	for _, u := range updates {
		if u.lit != nil {
			fc.closureLits[u.obj] = u.lit
		} else {
			delete(fc.closureLits, u.obj)
		}
		setWallOrigin(state, u.obj, u.wt, u.wd)
	}
}

func setWallOrigin(state *wallState, obj types.Object, wt, wd bool) {
	if wt {
		state.wallTime[obj] = true
		delete(state.wallDur, obj)
		return
	}
	if wd {
		state.wallDur[obj] = true
		delete(state.wallTime, obj)
		return
	}
	delete(state.wallTime, obj)
	delete(state.wallDur, obj)
}

func (fc *funcChecker) identObj(expr ast.Expr) types.Object {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok || id.Name == "_" {
		return nil
	}
	return fc.pass.TypesInfo.ObjectOf(id)
}

func (fc *funcChecker) clearIdent(expr ast.Expr, state *wallState) {
	if obj := fc.identObj(expr); obj != nil {
		delete(state.wallTime, obj)
		delete(state.wallDur, obj)
		delete(fc.closureLits, obj)
	}
}

type intWrite struct {
	node        ast.Node
	isConstInit bool
	val         int64
	inControl   bool
}

// funcOrigins tracks intraprocedural origins inside a single func Test*:
//   - envVars: variables derived from os.Getenv or os.LookupEnv
//   - singleInts: local variables assigned a single constant int and never mutated
//   - writes / zeroInit / addrTaken: per-variable write history for proving
//     entry values and body mutations of C-style for loops
type funcOrigins struct {
	pass       *analysis.Pass
	envVars    map[types.Object]bool
	singleInts map[types.Object]int64
	writes     map[types.Object][]intWrite
	zeroInit   map[types.Object]bool
	addrTaken  map[types.Object]bool
}

func collectFuncOrigins(pass *analysis.Pass, body *ast.BlockStmt) *funcOrigins {
	o := &funcOrigins{
		pass:       pass,
		envVars:    map[types.Object]bool{},
		singleInts: map[types.Object]int64{},
		writes:     map[types.Object][]intWrite{},
		zeroInit:   map[types.Object]bool{},
		addrTaken:  map[types.Object]bool{},
	}

	type binding struct {
		obj types.Object
		rhs ast.Expr
	}
	var bindings []binding

	var controlStack []bool
	var controlDepth int
	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil {
			if len(controlStack) > 0 {
				if controlStack[len(controlStack)-1] {
					controlDepth--
				}
				controlStack = controlStack[:len(controlStack)-1]
			}
			return false
		}
		isCtrl := false
		switch n.(type) {
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt, *ast.FuncLit:
			isCtrl = true
			controlDepth++
		}
		controlStack = append(controlStack, isCtrl)

		switch node := n.(type) {
		case *ast.AssignStmt:
			if node.Tok != token.ASSIGN && node.Tok != token.DEFINE {
				for _, lhs := range node.Lhs {
					if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && id.Name != "_" {
						if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
							o.writes[obj] = append(o.writes[obj], intWrite{node: node, inControl: controlDepth > 0})
						}
					}
				}
				return true
			}
			// Handle multi-return `v, ok := os.LookupEnv(...)` separately from 1:1 assignments.
			if len(node.Rhs) == 1 && len(node.Lhs) > 1 {
				rhs := node.Rhs[0]
				for _, lhs := range node.Lhs {
					if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && id.Name != "_" {
						if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
							bindings = append(bindings, binding{obj: obj, rhs: rhs})
							o.writes[obj] = append(o.writes[obj], intWrite{node: node, inControl: controlDepth > 0})
						}
					}
				}
				return true
			}
			if len(node.Lhs) == len(node.Rhs) {
				for i, lhs := range node.Lhs {
					id, ok := ast.Unparen(lhs).(*ast.Ident)
					if !ok || id.Name == "_" {
						continue
					}
					if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
						rhs := node.Rhs[i]
						bindings = append(bindings, binding{obj: obj, rhs: rhs})
						v, isConst := constantInt64(pass, rhs)
						o.writes[obj] = append(o.writes[obj], intWrite{
							node:        node,
							isConstInit: isConst,
							val:         v,
							inControl:   controlDepth > 0,
						})
					}
				}
			}
		case *ast.ValueSpec:
			if len(node.Values) == 0 {
				for _, id := range node.Names {
					if id.Name == "_" {
						continue
					}
					if obj := pass.TypesInfo.Defs[id]; obj != nil && isIntType(obj.Type()) {
						o.zeroInit[obj] = true
					}
				}
				return true
			}
			if len(node.Names) == len(node.Values) {
				for i, id := range node.Names {
					if id.Name == "_" {
						continue
					}
					if obj := pass.TypesInfo.Defs[id]; obj != nil {
						rhs := node.Values[i]
						bindings = append(bindings, binding{obj: obj, rhs: rhs})
						v, isConst := constantInt64(pass, rhs)
						o.writes[obj] = append(o.writes[obj], intWrite{
							node:        node,
							isConstInit: isConst,
							val:         v,
							inControl:   controlDepth > 0,
						})
					}
				}
			}
		case *ast.IncDecStmt:
			if id, ok := ast.Unparen(node.X).(*ast.Ident); ok && id.Name != "_" {
				if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
					o.writes[obj] = append(o.writes[obj], intWrite{node: node, inControl: controlDepth > 0})
				}
			}
		case *ast.UnaryExpr:
			if node.Op == token.AND {
				if id, ok := ast.Unparen(node.X).(*ast.Ident); ok && id.Name != "_" {
					if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
						o.addrTaken[obj] = true
					}
				}
			}
		}
		return true
	})

	for obj, ws := range o.writes {
		if len(ws) == 1 && ws[0].isConstInit && !o.addrTaken[obj] {
			o.singleInts[obj] = ws[0].val
		}
	}

	// Fixed-point propagation for env variables (`raw := os.Getenv("X"); enabled := raw != ""`).
	for {
		changed := false
		for _, b := range bindings {
			if !o.envVars[b.obj] && o.exprUsesEnv(b.rhs) {
				o.envVars[b.obj] = true
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	return o
}

// omittedInitStart returns the proven loop-entry value for loopObj in a
// ForStmt without an Init statement. It succeeds only when loopObj's address
// is never taken and its only mutation besides loopStmt.Post is either its
// zero-valued var declaration or a single unconditional constant assignment
// before loopStmt.
func (o *funcOrigins) omittedInitStart(loopObj types.Object, loopStmt *ast.ForStmt) (int64, bool) {
	if o.addrTaken[loopObj] {
		return 0, false
	}
	var otherWrites []intWrite
	for _, w := range o.writes[loopObj] {
		if w.node == loopStmt.Post {
			continue
		}
		otherWrites = append(otherWrites, w)
	}
	if len(otherWrites) == 0 {
		if o.zeroInit[loopObj] {
			return 0, true
		}
		return 0, false
	}
	if len(otherWrites) == 1 {
		w := otherWrites[0]
		if w.isConstInit && !w.inControl && w.node.Pos() < loopStmt.Pos() {
			return w.val, true
		}
	}
	return 0, false
}

func (o *funcOrigins) resolveInt64(expr ast.Expr) (int64, bool) {
	if v, ok := constantInt64(o.pass, expr); ok {
		return v, true
	}
	if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
		if obj := o.pass.TypesInfo.ObjectOf(id); obj != nil {
			v, ok := o.singleInts[obj]
			return v, ok
		}
	}
	return 0, false
}

func (o *funcOrigins) exprUsesEnv(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		switch node := n.(type) {
		case *ast.CallExpr:
			if astutil.IsPackageFunc(o.pass, node, "os", "Getenv", "LookupEnv") {
				found = true
				return false
			}
		case *ast.Ident:
			if obj := o.pass.TypesInfo.ObjectOf(node); obj != nil && o.envVars[obj] {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func (o *funcOrigins) isEnvGatedSkip(stmt *ast.IfStmt) bool {
	if !o.exprUsesEnv(stmt.Cond) {
		return false
	}
	elseBlk, _ := stmt.Else.(*ast.BlockStmt)
	return blockHasSkip(o.pass, stmt.Body) || blockHasSkip(o.pass, elseBlk)
}

func blockHasSkip(pass *analysis.Pass, body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		if _, ok := n.(*ast.FuncLit); ok {
			return false
		}
		if call, ok := n.(*ast.CallExpr); ok && isTestingSkip(pass, call) {
			found = true
			return false
		}
		return true
	})
	return found
}

func (fc *funcChecker) isWallTime(expr ast.Expr, state *wallState) bool {
	if expr == nil {
		return false
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return state.wallTime[fc.pass.TypesInfo.ObjectOf(e)]
	case *ast.CallExpr:
		if astutil.IsPackageFunc(fc.pass, e, "time", "Now") {
			return !fc.inBubble(e)
		}
		if isTimeMethod(fc.pass, e, "UTC", "Local", "In", "Add", "AddDate", "Round", "Truncate") {
			if recv := methodReceiver(fc.pass, e); recv != nil {
				return fc.isWallTime(recv, state)
			}
			if len(e.Args) > 0 {
				return fc.isWallTime(e.Args[0], state)
			}
		}
	}
	return false
}

func (fc *funcChecker) isWallSubCall(call *ast.CallExpr, state *wallState) bool {
	if !isTimeMethod(fc.pass, call, "Sub") {
		return false
	}
	recv := methodReceiver(fc.pass, call)
	if recv == nil && len(call.Args) == 2 {
		return fc.isWallTime(call.Args[0], state) || fc.isWallTime(call.Args[1], state)
	}
	return fc.isWallTime(recv, state) || fc.isWallTime(astutil.ArgAt(call, 0), state)
}

func (fc *funcChecker) isWallDur(expr ast.Expr, state *wallState) bool {
	if expr == nil {
		return false
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return state.wallDur[fc.pass.TypesInfo.ObjectOf(e)]
	case *ast.UnaryExpr:
		if e.Op == token.ADD || e.Op == token.SUB {
			return fc.isWallDur(e.X, state)
		}
	case *ast.BinaryExpr:
		switch e.Op {
		case token.ADD, token.SUB, token.MUL, token.QUO, token.REM:
			return fc.isWallDur(e.X, state) || fc.isWallDur(e.Y, state)
		default:
		}
	case *ast.CallExpr:
		if astutil.IsPackageFunc(fc.pass, e, "time", "Since") {
			return !fc.inBubble(e) || fc.isWallTime(astutil.ArgAt(e, 0), state)
		}
		if fc.isWallSubCall(e, state) {
			return true
		}
		if isDurationMethod(fc.pass, e, "Abs", "Round", "Truncate", "Seconds", "Milliseconds", "Microseconds", "Nanoseconds", "Minutes", "Hours") {
			if recv := methodReceiver(fc.pass, e); recv != nil {
				return fc.isWallDur(recv, state)
			}
			if len(e.Args) > 0 {
				return fc.isWallDur(e.Args[0], state)
			}
		}
		// Numeric/duration conversion such as float64(elapsed) or time.Duration(x).
		if tv, ok := fc.pass.TypesInfo.Types[e.Fun]; ok && tv.IsType() && len(e.Args) == 1 {
			return fc.isWallDur(e.Args[0], state)
		}
	}
	return false
}

// inPollingLoopExpr reports whether the expression at stack[len-1] sits inside
// a polling loop condition: a ForStmt.Cond with no init statement or counter
// post-statement (`for time.Since(start) < timeout` or `for ; time.Since(start)
// < timeout; sleep()`), an `if` that exits an enclosing polling loop (not a
// counted for-loop or range loop), or a testify Eventually/Never callback.
func inPollingLoopExpr(pass *analysis.Pass, stack []ast.Node) bool {
	if inTestifyPollingCallback(pass, stack) {
		return true
	}
	for i := len(stack) - 2; i >= 0; i-- {
		switch p := stack[i].(type) {
		case *ast.ForStmt:
			return i+1 < len(stack) && p.Cond == stack[i+1] && p.Init == nil && postUpdatedObj(pass, p.Post) == nil
		case *ast.IfStmt:
			if i+1 < len(stack) && p.Cond == stack[i+1] && bodyExitsLoop(pass, p.Body) && hasEnclosingPollLoop(pass, stack[:i]) {
				return true
			}
			return false
		case *ast.BlockStmt, *ast.FuncLit:
			return false
		}
	}
	return false
}

func inTestifyPollingCallback(pass *analysis.Pass, stack []ast.Node) bool {
	for i := len(stack) - 1; i >= 1; i-- {
		lit, ok := stack[i].(*ast.FuncLit)
		if !ok {
			continue
		}
		for j := i - 1; j >= 0; j-- {
			if _, ok := stack[j].(*ast.ParenExpr); ok {
				continue
			}
			call, ok := stack[j].(*ast.CallExpr)
			if ok && astutil.IsTestifyFunc(pass, call, astutil.TestifyPollingFuncs...) {
				for _, arg := range call.Args {
					if ast.Unparen(arg) == lit {
						return true
					}
				}
			}
			break
		}
	}
	return false
}

func bodyExitsLoop(pass *analysis.Pass, body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	for _, stmt := range body.List {
		switch s := stmt.(type) {
		case *ast.BranchStmt:
			if s.Tok == token.BREAK {
				return true
			}
		case *ast.ReturnStmt:
			return true
		case *ast.ExprStmt:
			if call, ok := ast.Unparen(s.X).(*ast.CallExpr); ok && isTerminatingCall(pass, call) {
				return true
			}
		}
	}
	return false
}

// isTerminatingCall reports calls that immediately abort the current test or
// goroutine: panic, t.Fatal/Fatalf/FailNow/Skip/Skipf/SkipNow, and
// require.Fail/Failf/FailNow/FailNowf.
func isTerminatingCall(pass *analysis.Pass, call *ast.CallExpr) bool {
	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok {
		if b, ok := pass.TypesInfo.Uses[id].(*types.Builtin); ok && b.Name() == "panic" {
			return true
		}
	}
	if isTestingMethod(pass, call, "Fatal", "Fatalf", "FailNow", "Skip", "Skipf", "SkipNow") {
		return true
	}
	return astutil.IsPackageFunc(pass, call, "github.com/stretchr/testify/require", "Fail", "Failf", "FailNow", "FailNowf")
}

// hasEnclosingPollLoop reports whether ancestors contains an enclosing polling
// *ast.ForStmt, crossing no FuncLit or RangeStmt boundary. Loops with no
// condition (`for {}` or `for attempt := 1; ; attempt++ {}`), uncounted loops
// (`for !ready() {}`), and loops with a non-counter condition (`for ; !ready();
// tick() {}`) count as polling loops. Counted loops (`for i := 0; i < N; i++`,
// `for size := 1; size <= 64; size *= 2`) and range loops return false.
func hasEnclosingPollLoop(pass *analysis.Pass, ancestors []ast.Node) bool {
	for _, ancestor := range slices.Backward(ancestors) {
		switch loop := ancestor.(type) {
		case *ast.ForStmt:
			if loop.Cond == nil || (loop.Init == nil && loop.Post == nil) {
				return true
			}
			return !isCounterBoundLoop(pass, loop)
		case *ast.RangeStmt, *ast.FuncLit:
			return false
		}
	}
	return false
}

// postUpdatedObj returns the variable updated by a for-loop post statement
// (`i++`, `i += 2`, `size *= 2`, `i = ...`), or nil when post does not update
// an identifier (for example, `time.Sleep(tick)`).
func postUpdatedObj(pass *analysis.Pass, post ast.Stmt) types.Object {
	switch s := post.(type) {
	case *ast.IncDecStmt:
		if id, ok := ast.Unparen(s.X).(*ast.Ident); ok {
			return pass.TypesInfo.ObjectOf(id)
		}
	case *ast.AssignStmt:
		if len(s.Lhs) == 1 {
			if id, ok := ast.Unparen(s.Lhs[0]).(*ast.Ident); ok {
				return pass.TypesInfo.ObjectOf(id)
			}
		}
	}
	return nil
}

// isCounterBoundLoop reports whether loop's condition compares a variable
// updated by loop.Post (linear or geometric, such as `for i := 0; i < n; i++`
// or `for size := 1; size <= 64; size *= 2`).
func isCounterBoundLoop(pass *analysis.Pass, loop *ast.ForStmt) bool {
	cond, ok := ast.Unparen(loop.Cond).(*ast.BinaryExpr)
	if !ok || !isOrderOp(cond.Op) {
		return false
	}
	loopObj := postUpdatedObj(pass, loop.Post)
	if loopObj == nil {
		return false
	}
	_, _, _, matched := splitLoopCondForObj(pass, cond, loopObj)
	return matched
}

var testifyOrderFuncs = []string{
	"Less", "Lessf",
	"LessOrEqual", "LessOrEqualf",
	"Greater", "Greaterf",
	"GreaterOrEqual", "GreaterOrEqualf",
}

func (fc *funcChecker) checkTestifyDurationCompare(call *ast.CallExpr, state *wallState) {
	if !astutil.IsTestifyFunc(fc.pass, call, testifyOrderFuncs...) {
		return
	}
	e1, e2 := testifyCompareArgs(fc.pass, call)
	if fc.isWallDur(e1, state) || fc.isWallDur(e2, state) {
		fc.reportf(call.Pos(), "%s compares wall-clock duration in a Test function; move timing measurements to func Benchmark* or run under testing/synctest", astutil.CalleeName(fc.pass, call))
	}
}

func testifyCompareArgs(pass *analysis.Pass, call *ast.CallExpr) (ast.Expr, ast.Expr) {
	sig, ok := pass.TypesInfo.TypeOf(call.Fun).(*types.Signature)
	if !ok {
		return nil, nil
	}
	params := sig.Params()
	e1Idx, e2Idx := -1, -1
	for i := range params.Len() {
		switch params.At(i).Name() {
		case "e1":
			e1Idx = i
		case "e2":
			e2Idx = i
		}
	}
	if e1Idx >= 0 && e2Idx >= 0 {
		return astutil.ArgAt(call, e1Idx), astutil.ArgAt(call, e2Idx)
	}
	return nil, nil
}

func checkMemProbe(pass *analysis.Pass, call *ast.CallExpr, reportf func(token.Pos, string, ...any)) {
	switch {
	case astutil.IsPackageFunc(pass, call, "testing", "AllocsPerRun"),
		astutil.IsPackageFunc(pass, call, "runtime", "ReadMemStats"),
		astutil.IsPackageFunc(pass, call, "runtime/debug", "ReadGCStats"):
		reportf(call.Pos(), "%s probes process-global allocations or memory in a Test function; move memory/allocation checks to func Benchmark* with b.ReportAllocs() and -benchmem", astutil.CalleeName(pass, call))
	case astutil.IsPackageFunc(pass, call, "runtime/debug", "SetMemoryLimit"):
		reportf(call.Pos(), "debug.SetMemoryLimit changes the process-wide memory limit in a Test function; move it to func Benchmark*")
	}
}

// constantForLoopIterations extracts the constant iteration count of a linear
// C-style for loop (`for i := start; i < N; i++` or downward `i--`) along with
// the AST expression carrying the bound.
func constantForLoopIterations(pass *analysis.Pass, stmt *ast.ForStmt, origins *funcOrigins) (ast.Expr, int64, bool) {
	cond, ok := ast.Unparen(stmt.Cond).(*ast.BinaryExpr)
	if !ok || !isOrderOp(cond.Op) {
		return nil, 0, false
	}
	loopObj, step, ok := linearLoopStepFromPost(pass, stmt.Post, origins)
	if !ok || step == 0 {
		return nil, 0, false
	}
	loopVar, op, boundExpr, ok := splitLoopCondForObj(pass, cond, loopObj)
	if !ok {
		return nil, 0, false
	}
	if origins.addrTaken[loopObj] || (stmt.Body != nil && slices.ContainsFunc(origins.writes[loopObj], func(w intWrite) bool {
		return w.node != stmt.Post && w.node.Pos() >= stmt.Body.Pos() && w.node.Pos() < stmt.Body.End()
	})) {
		return nil, 0, false
	}

	var start int64
	var initExpr ast.Expr
	if expr := loopInitExpr(stmt.Init, loopObj, pass); expr != nil {
		v, ok := origins.resolveInt64(expr)
		if !ok {
			return nil, 0, false
		}
		start = v
		initExpr = expr
	} else if stmt.Init == nil {
		// When Init is omitted (`k := 4990; for ; k < 5000; k++`), only count
		// iterations when loopObj's entry value is proven and stmt.Post is its
		// only mutation.
		v, ok := origins.omittedInitStart(loopObj, stmt)
		if !ok {
			return nil, 0, false
		}
		start = v
	} else {
		return nil, 0, false
	}

	boundVal, ok := origins.resolveInt64(boundExpr)
	if !ok {
		return nil, 0, false
	}

	switch {
	case step > 0 && (op == token.LSS || op == token.LEQ):
		if op == token.LSS {
			if boundVal <= start {
				return nil, 0, false
			}
			return boundExpr, (boundVal - start + step - 1) / step, true
		}
		if boundVal < start {
			return nil, 0, false
		}
		return boundExpr, (boundVal-start)/step + 1, true

	case step < 0 && (op == token.GTR || op == token.GEQ):
		negStep := -step
		if initExpr == nil {
			initExpr = loopVar
		}
		if op == token.GTR {
			if start <= boundVal {
				return nil, 0, false
			}
			return initExpr, (start - boundVal + negStep - 1) / negStep, true
		}
		if start < boundVal {
			return nil, 0, false
		}
		return initExpr, (start-boundVal)/negStep + 1, true
	}
	return nil, 0, false
}

// splitLoopCondForObj normalizes `v < bound` or `bound > v` into (v, op, bound)
// by matching loopObj on either side of cond.
func splitLoopCondForObj(pass *analysis.Pass, cond *ast.BinaryExpr, loopObj types.Object) (*ast.Ident, token.Token, ast.Expr, bool) {
	if id, ok := ast.Unparen(cond.X).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(id) == loopObj {
		return id, cond.Op, cond.Y, true
	}
	if id, ok := ast.Unparen(cond.Y).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(id) == loopObj {
		return id, flipOrderOp(cond.Op), cond.X, true
	}
	return nil, token.ILLEGAL, nil, false
}

func flipOrderOp(op token.Token) token.Token {
	switch op {
	case token.LSS:
		return token.GTR
	case token.LEQ:
		return token.GEQ
	case token.GTR:
		return token.LSS
	case token.GEQ:
		return token.LEQ
	default:
		return op
	}
}

// linearLoopStepFromPost identifies the induction variable and constant
// additive step from a for-loop post statement (positive for increment,
// negative for decrement). Geometric loops (`i *= 2`, `i <<= 1`) return ok=false.
func linearLoopStepFromPost(pass *analysis.Pass, post ast.Stmt, origins *funcOrigins) (types.Object, int64, bool) {
	switch s := post.(type) {
	case *ast.IncDecStmt:
		id, ok := ast.Unparen(s.X).(*ast.Ident)
		if !ok {
			return nil, 0, false
		}
		loopObj := pass.TypesInfo.ObjectOf(id)
		if loopObj == nil {
			return nil, 0, false
		}
		if s.Tok == token.INC {
			return loopObj, 1, true
		}
		if s.Tok == token.DEC {
			return loopObj, -1, true
		}
	case *ast.AssignStmt:
		if len(s.Lhs) != 1 || len(s.Rhs) != 1 {
			return nil, 0, false
		}
		id, ok := ast.Unparen(s.Lhs[0]).(*ast.Ident)
		if !ok {
			return nil, 0, false
		}
		loopObj := pass.TypesInfo.ObjectOf(id)
		if loopObj == nil {
			return nil, 0, false
		}
		switch s.Tok {
		case token.ADD_ASSIGN:
			v, ok := origins.resolveInt64(s.Rhs[0])
			return loopObj, v, ok
		case token.SUB_ASSIGN:
			v, ok := origins.resolveInt64(s.Rhs[0])
			return loopObj, -v, ok
		case token.ASSIGN:
			bin, ok := ast.Unparen(s.Rhs[0]).(*ast.BinaryExpr)
			if !ok {
				return nil, 0, false
			}
			switch bin.Op {
			case token.ADD:
				if lhs, ok := ast.Unparen(bin.X).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(lhs) == loopObj {
					v, ok := origins.resolveInt64(bin.Y)
					return loopObj, v, ok
				}
				if rhs, ok := ast.Unparen(bin.Y).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(rhs) == loopObj {
					v, ok := origins.resolveInt64(bin.X)
					return loopObj, v, ok
				}
			case token.SUB:
				if lhs, ok := ast.Unparen(bin.X).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(lhs) == loopObj {
					v, ok := origins.resolveInt64(bin.Y)
					return loopObj, -v, ok
				}
			default:
			}
		default:
		}
	}
	return nil, 0, false
}

func loopInitExpr(init ast.Stmt, loopObj types.Object, pass *analysis.Pass) ast.Expr {
	assign, ok := init.(*ast.AssignStmt)
	if !ok || (assign.Tok != token.ASSIGN && assign.Tok != token.DEFINE) || len(assign.Lhs) != len(assign.Rhs) {
		return nil
	}
	for i, lhs := range assign.Lhs {
		if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(id) == loopObj {
			return assign.Rhs[i]
		}
	}
	return nil
}

// isByteOrSizeLoop reports whether a loop bound represents a byte or buffer
// size rather than a large row/iteration count. Power-of-two bounds up to
// 64 KiB and bit-shift / `* 1024` expressions are treated as byte/size
// constants unless the bound names a row/record/item count; larger powers of
// two (such as 1 << 20) are exempted only when the loop body writes bytes.
func isByteOrSizeLoop(pass *analysis.Pass, boundExpr ast.Expr, bound int64, body *ast.BlockStmt) bool {
	if boundExpr == nil {
		return false
	}
	if hasRowCountName(boundExpr) {
		return false
	}
	if hasExplicitByteName(boundExpr) {
		return true
	}
	if hasShiftOr1024(pass, boundExpr) || isPowerOfTwo(bound) {
		if bound <= maxUncheckedPowerOfTwo {
			return true
		}
		return bodyWritesBytes(pass, body)
	}
	return false
}

func isPowerOfTwo(n int64) bool {
	return n >= 1024 && (n&(n-1)) == 0
}

func hasRowCountName(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		for _, w := range splitWords(id.Name) {
			switch w {
			case "row", "rows", "item", "items", "record", "records",
				"entry", "entries", "msg", "msgs", "message", "messages",
				"doc", "docs", "document", "documents", "node", "nodes",
				"issue", "issues", "user", "users", "event", "events",
				"seed", "seeds", "count", "num", "total", "batch", "batches":
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func hasExplicitByteName(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		for _, w := range splitWords(id.Name) {
			switch w {
			case "byte", "bytes", "buf", "buffer",
				"kb", "mb", "gb", "kib", "mib", "gib",
				"char", "chars", "rune", "runes", "bit", "bits",
				"pixel", "pixels", "octet", "octets":
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func hasShiftOr1024(pass *analysis.Pass, expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		bin, ok := n.(*ast.BinaryExpr)
		if !ok {
			return true
		}
		if bin.Op == token.SHL {
			found = true
			return false
		}
		if bin.Op == token.MUL {
			if v, ok := constantInt64(pass, bin.X); ok && v == 1024 {
				found = true
				return false
			}
			if v, ok := constantInt64(pass, bin.Y); ok && v == 1024 {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func bodyWritesBytes(pass *analysis.Pass, body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		if found {
			return false
		}
		switch node := n.(type) {
		case *ast.AssignStmt:
			for _, lhs := range node.Lhs {
				idx, ok := ast.Unparen(lhs).(*ast.IndexExpr)
				if !ok {
					continue
				}
				if isByteSliceOrArray(pass.TypesInfo.TypeOf(idx.X)) {
					found = true
					return false
				}
			}
		case *ast.CallExpr:
			if sel, ok := ast.Unparen(node.Fun).(*ast.SelectorExpr); ok {
				switch sel.Sel.Name {
				case "Write", "WriteByte", "WriteRune", "WriteString":
					if isByteWriterType(pass.TypesInfo.TypeOf(sel.X)) {
						found = true
						return false
					}
				}
			}
			if id, ok := ast.Unparen(node.Fun).(*ast.Ident); ok {
				if b, ok := pass.TypesInfo.Uses[id].(*types.Builtin); ok && b.Name() == "append" && len(node.Args) > 0 {
					if isByteSliceOrArray(pass.TypesInfo.TypeOf(node.Args[0])) {
						found = true
						return false
					}
				}
			}
		}
		return true
	})
	return found
}

func isByteWriterType(typ types.Type) bool {
	if typ == nil {
		return false
	}
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	switch named.Obj().Pkg().Path() + "." + named.Obj().Name() {
	case "bytes.Buffer", "strings.Builder", "bufio.Writer":
		return true
	default:
		return false
	}
}

func isByteSliceOrArray(typ types.Type) bool {
	if typ == nil {
		return false
	}
	var elem types.Type
	switch t := typ.Underlying().(type) {
	case *types.Slice:
		elem = t.Elem()
	case *types.Array:
		elem = t.Elem()
	default:
		return false
	}
	basic, ok := elem.Underlying().(*types.Basic)
	return ok && basic.Kind() == types.Uint8
}

func checkSQLGenerator(pass *analysis.Pass, fnBody *ast.BlockStmt, expr ast.Expr, parent ast.Node, reportedConsts map[*types.Const]bool, reportf func(token.Pos, string, ...any)) {
	// Check only maximal constant string expressions so `"a" + "b"` is examined
	// once as a single string and not again on each child literal.
	if pExpr, ok := parent.(ast.Expr); ok {
		if tv, ok := pass.TypesInfo.Types[pExpr]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
			return
		}
	}
	var pkgConst *types.Const
	if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
		if c, ok := pass.TypesInfo.Uses[id].(*types.Const); ok {
			// A const declared inside this Test* body is already checked at its RHS.
			if c.Pos() >= fnBody.Pos() && c.Pos() <= fnBody.End() {
				return
			}
			if reportedConsts[c] {
				return
			}
			pkgConst = c
		}
	}
	tv, ok := pass.TypesInfo.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return
	}
	sql := constant.StringVal(tv.Value)
	if kind, bound, ok := largeSQLGeneratorBound(sql); ok {
		if pkgConst != nil {
			reportedConsts[pkgConst] = true
		}
		reportf(expr.Pos(), "SQL %s generates %d rows in a Test function; use injectable small page/batch sizes in Test* or move to func Benchmark*", kind, bound)
	}
}

func largeSQLGeneratorBound(sql string) (string, int64, bool) {
	masked := sqlmask.Mask(sql, true)
	var maxGen int64
	for _, m := range generateSeriesRE.FindAllStringSubmatch(masked, -1) {
		start, err1 := parseSQLInt(m[1])
		stop, err2 := parseSQLInt(m[2])
		if err1 != nil || err2 != nil {
			continue
		}
		step := int64(1)
		if m[3] != "" {
			var err3 error
			step, err3 = parseSQLInt(m[3])
			if err3 != nil || step <= 0 {
				continue
			}
		}
		if stop < start {
			continue
		}
		rows := (stop-start)/step + 1
		if rows > maxGen {
			maxGen = rows
		}
	}
	if maxGen >= largeLoopBound {
		return "generate_series", maxGen, true
	}

	locs := withRecursiveRE.FindAllStringIndex(masked, -1)
	if len(locs) == 0 {
		return "", 0, false
	}
	var maxRec int64
	for i, loc := range locs {
		end := len(masked)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		segment := masked[loc[1]:end]
		ctes, rest := parseRecursiveCTEBodies(segment)
		for _, body := range ctes {
			rows := recursiveCTERows(body, rest)
			if rows > maxRec {
				maxRec = rows
			}
		}
	}
	if maxRec >= largeLoopBound {
		return "WITH RECURSIVE", maxRec, true
	}
	return "", 0, false
}

// parseRecursiveCTEBodies extracts the balanced `AS (...)` body of each CTE
// following `WITH RECURSIVE` in already-masked SQL, and returns the remainder
// of the current SQL statement (up to the first top-level semicolon).
func parseRecursiveCTEBodies(s string) (bodies []string, tail string) {
	pos := 0
	for pos < len(s) {
		pos = skipSpaces(s, pos)
		asIdx := findASOpenParen(s, pos)
		if asIdx < 0 {
			break
		}
		closeIdx := sqlmask.MatchParen(s, asIdx)
		if closeIdx < 0 {
			break
		}
		bodies = append(bodies, s[asIdx+1:closeIdx])
		pos = skipSpaces(s, closeIdx+1)
		if pos < len(s) && s[pos] == ',' {
			pos++
			continue
		}
		break
	}
	stmtEnd := findTopLevelSemicolon(s, pos)
	return bodies, s[pos:stmtEnd]
}

// recursiveCTERows returns the generated row count for a single masked
// recursive CTE body when it is a linear numeric counter generator
// (`SELECT/VALUES <start> UNION [ALL] SELECT <col> + <step> ...`).
// Hierarchy/graph CTEs and non-linear recurrences return 0.
func recursiveCTERows(body, outerStmt string) int64 {
	unionLoc := unionSplitRE.FindStringIndex(body)
	if unionLoc == nil {
		return 0
	}
	seedPart := body[:unionLoc[0]]
	recPart := body[unionLoc[1]:]

	seedMatch := recursiveSeedRE.FindStringSubmatch(seedPart)
	if len(seedMatch) != 2 {
		return 0
	}
	start, err := parseSQLInt(seedMatch[1])
	if err != nil {
		return 0
	}

	counterCol, step, ok := parseRecursiveStep(recPart)
	if !ok || step <= 0 {
		return 0
	}

	var rows int64
	hasWhereBound := false
	for _, wm := range recursiveWhereClauseRE.FindAllStringSubmatch(recPart, -1) {
		// Disjunctive OR branches widen the bound (take max); conjunctive AND
		// predicates within one branch narrow it (take min).
		for _, branch := range recursiveOrSplitRE.Split(wm[1], -1) {
			var branchRows int64
			hasBranchBound := false
			for _, bm := range recursiveWhereBoundRE.FindAllStringSubmatch(branch, -1) {
				if !strings.EqualFold(bm[1], counterCol) {
					continue
				}
				stop, err := parseSQLInt(bm[3])
				if err != nil {
					continue
				}
				var boundRows int64
				if bm[2] == "<" {
					if stop <= start {
						boundRows = 1
					} else {
						boundRows = (stop-start-1)/step + 2
					}
				} else {
					if stop < start {
						boundRows = 1
					} else {
						boundRows = (stop-start)/step + 2
					}
				}
				if !hasBranchBound || boundRows < branchRows {
					branchRows = boundRows
					hasBranchBound = true
				}
			}
			if hasBranchBound && (!hasWhereBound || branchRows > rows) {
				rows = branchRows
				hasWhereBound = true
			}
		}
	}

	if hasWhereBound {
		// Only a LIMIT inside the recursive member caps recursive generation;
		// an outer LIMIT (such as `SELECT count(*) FROM n LIMIT 1`) does not
		// stop the CTE from materializing its rows.
		if recLimit, ok := minSQLLimit(recPart); ok && recLimit < rows {
			return recLimit
		}
		return rows
	}
	if limit, ok := minSQLLimit(recPart, outerStmt); ok {
		return limit
	}
	return 0
}

func parseRecursiveStep(recPart string) (col string, step int64, ok bool) {
	if m := recursiveStepColPlusRE.FindStringSubmatch(recPart); len(m) == 3 {
		v, err := parseSQLInt(m[2])
		if err == nil && v > 0 {
			return m[1], v, true
		}
	}
	if m := recursiveStepPlusColRE.FindStringSubmatch(recPart); len(m) == 3 {
		v, err := parseSQLInt(m[1])
		if err == nil && v > 0 {
			return m[2], v, true
		}
	}
	return "", 0, false
}

func minSQLLimit(parts ...string) (int64, bool) {
	var minLim int64
	found := false
	for _, p := range parts {
		for _, m := range recursiveLimitRE.FindAllStringSubmatch(p, -1) {
			lim, err := parseSQLInt(m[1])
			if err != nil || lim < 0 {
				continue
			}
			if !found || lim < minLim {
				minLim = lim
				found = true
			}
		}
	}
	return minLim, found
}

// findASOpenParen scans masked SQL from start to find the `(` immediately
// following the CTE's `AS` keyword (skipping optional column list and
// optional `MATERIALIZED` / `NOT MATERIALIZED`).
func findASOpenParen(s string, start int) int {
	depth := 0
	for i := start; i < len(s); {
		i = skipSpaces(s, i)
		if i >= len(s) {
			return -1
		}
		ch := s[i]
		if ch == ';' && depth == 0 {
			return -1
		}
		if ch == '(' {
			depth++
			i++
			continue
		}
		if ch == ')' {
			if depth > 0 {
				depth--
			}
			i++
			continue
		}
		if depth == 0 && isSQLIdentStart(ch) {
			j := i + 1
			for j < len(s) && isSQLIdentPart(s[j]) {
				j++
			}
			word := strings.ToLower(s[i:j])
			i = j
			if word == "as" {
				k := skipSpaces(s, i)
				// Skip optional `NOT MATERIALIZED` or `MATERIALIZED`.
				for {
					k = skipSpaces(s, k)
					if k >= len(s) || !isSQLIdentStart(s[k]) {
						break
					}
					wEnd := k + 1
					for wEnd < len(s) && isSQLIdentPart(s[wEnd]) {
						wEnd++
					}
					kw := strings.ToLower(s[k:wEnd])
					if kw == "not" || kw == "materialized" {
						k = wEnd
						continue
					}
					break
				}
				k = skipSpaces(s, k)
				if k < len(s) && s[k] == '(' {
					return k
				}
				return -1
			}
			continue
		}
		i++
	}
	return -1
}

func findTopLevelSemicolon(s string, start int) int {
	depth := 0
	for i := start; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			if depth > 0 {
				depth--
			}
		case ';':
			if depth == 0 {
				return i
			}
		}
	}
	return len(s)
}

func skipSpaces(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	return i
}

func isSQLIdentStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isSQLIdentPart(b byte) bool {
	return isSQLIdentStart(b) || (b >= '0' && b <= '9')
}

func parseSQLInt(s string) (int64, error) {
	return strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 10, 64)
}

func isScaleDrillName(name string) bool {
	rest := strings.TrimPrefix(name, "Test")
	for _, w := range splitWords(rest) {
		switch w {
		case "bench", "benches", "benchmark", "benchmarks",
			"scale", "scales", "scaling",
			"stress", "stresses", "stressing",
			"perf", "performance",
			"soak", "soaks", "soaking",
			"drill", "drills":
			return true
		}
	}
	return false
}

// splitWords splits a camelCase, snake_case, or digit-delimited identifier
// into lowercased words.
func splitWords(name string) []string {
	runes := []rune(name)
	var words []string
	start := 0
	for i := 1; i <= len(runes); i++ {
		if i < len(runes) && !wordBoundary(runes, i) {
			continue
		}
		word := strings.ToLower(strings.Trim(string(runes[start:i]), "_"))
		if word != "" {
			words = append(words, word)
		}
		start = i
	}
	return words
}

func wordBoundary(runes []rune, i int) bool {
	prev, cur := runes[i-1], runes[i]
	switch {
	case prev == '_' || cur == '_':
		return true
	case unicode.IsDigit(prev) != unicode.IsDigit(cur):
		return true
	case unicode.IsUpper(cur) && !unicode.IsUpper(prev):
		return true
	case unicode.IsUpper(cur) && i+1 < len(runes) && unicode.IsLower(runes[i+1]):
		return true
	}
	return false
}

func isTestFunc(pass *analysis.Pass, fn *ast.FuncDecl) bool {
	if fn.Recv != nil {
		return false
	}
	name := fn.Name.Name
	if !strings.HasPrefix(name, "Test") {
		return false
	}
	if len(name) > len("Test") {
		r, _ := utf8.DecodeRuneInString(name[len("Test"):])
		if unicode.IsLower(r) {
			return false
		}
	}
	obj, ok := pass.TypesInfo.Defs[fn.Name].(*types.Func)
	if !ok {
		return false
	}
	sig, ok := obj.Type().(*types.Signature)
	if !ok || sig.Params().Len() != 1 || sig.Results().Len() != 0 {
		return false
	}
	ptr, ok := types.Unalias(sig.Params().At(0).Type()).(*types.Pointer)
	if !ok {
		return false
	}
	named, ok := types.Unalias(ptr.Elem()).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "testing" && named.Obj().Name() == "T"
}

func isTestingSkip(pass *analysis.Pass, call *ast.CallExpr) bool {
	return isTestingMethod(pass, call, "Skip", "Skipf", "SkipNow")
}

func isTestingMethod(pass *analysis.Pass, call *ast.CallExpr, names ...string) bool {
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

func isOrderOp(op token.Token) bool {
	switch op {
	case token.LSS, token.LEQ, token.GTR, token.GEQ:
		return true
	default:
		return false
	}
}

func isTimeMethod(pass *analysis.Pass, call *ast.CallExpr, names ...string) bool {
	return isNamedTypeMethod(pass, call, "time", "Time", names...)
}

func isDurationMethod(pass *analysis.Pass, call *ast.CallExpr, names ...string) bool {
	return isNamedTypeMethod(pass, call, "time", "Duration", names...)
}

func isNamedTypeMethod(pass *analysis.Pass, call *ast.CallExpr, pkgPath, typeName string, names ...string) bool {
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != pkgPath || !slices.Contains(names, fn.Name()) {
		return false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	typ := sig.Recv().Type()
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == pkgPath && named.Obj().Name() == typeName
}

func methodReceiver(pass *analysis.Pass, call *ast.CallExpr) ast.Expr {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	if tv, ok := pass.TypesInfo.Types[sel.X]; ok && tv.IsType() {
		return nil
	}
	return sel.X
}

func constantInt64(pass *analysis.Pass, expr ast.Expr) (int64, bool) {
	if expr == nil {
		return 0, false
	}
	tv, ok := pass.TypesInfo.Types[expr]
	if !ok || tv.Value == nil {
		return 0, false
	}
	if tv.Value.Kind() != constant.Int && tv.Value.Kind() != constant.Float {
		return 0, false
	}
	iv := constant.ToInt(tv.Value)
	if iv.Kind() != constant.Int {
		return 0, false
	}
	return constant.Int64Val(iv)
}

func isIntType(typ types.Type) bool {
	if typ == nil {
		return false
	}
	basic, ok := typ.Underlying().(*types.Basic)
	return ok && (basic.Info()&types.IsInteger) != 0
}

func parentNode(stack []ast.Node) ast.Node {
	if len(stack) == 0 {
		return nil
	}
	return stack[len(stack)-1]
}
