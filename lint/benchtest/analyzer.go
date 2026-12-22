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
	"golang.org/x/tools/go/ast/edge"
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
	largeLoopBound         int64 = 1000
	maxUncheckedPowerOfTwo int64 = 65536
	largeTruncateBytes     int64 = 16 << 20
	maxClosureEnvDepth           = 4
)

var (
	generateSeriesRE       = regexp.MustCompile(`(?i)\bgenerate_series\s*\(\s*([0-9_]+)\s*,\s*([0-9_]+)(?:\s*,\s*([0-9_]+))?\s*\)`)
	withRecursiveRE        = regexp.MustCompile(`(?i)\bwith\s+recursive\b`)
	unionSplitRE           = regexp.MustCompile(`(?i)\bunion(?:\s+all)?\b`)
	recursiveSeedStartRE   = regexp.MustCompile(`(?i)^\s*(?:values\s*\(\s*|select\s+)([0-9_]+)`)
	recursiveStepColPlusRE = regexp.MustCompile(`(?i)(?:values\s*\(\s*|\bselect\s+)(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)\s*\+\s*([0-9_]+)(?:\s+(?:as\s+)?[a-z_][a-z0-9_]*)?\s*(?:,|\)|\bfrom\b|$)`)
	recursiveStepPlusColRE = regexp.MustCompile(`(?i)(?:values\s*\(\s*|\bselect\s+)([0-9_]+)\s*\+\s*(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)(?:\s+(?:as\s+)?[a-z_][a-z0-9_]*)?\s*(?:,|\)|\bfrom\b|$)`)
	standaloneWhereColRE   = regexp.MustCompile(`(?i)^(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)\s*(<=|<|>=|>)\s*([0-9_]+)$`)
	standaloneWhereRevRE   = regexp.MustCompile(`(?i)^([0-9_]+)\s*(<=|<)\s*(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)$`)
	recursiveLimitNumRE    = regexp.MustCompile(`(?i)^limit\s+([0-9_]+)`)
)

type declCacheKey struct {
	decl      *ast.FuncDecl
	inBubble  bool
	inPolling bool
}

type pkgContext struct {
	pass             *analysis.Pass
	inBubble         func(ast.Node) bool
	helpers          map[types.Object]*ast.FuncDecl
	originsByDecl    map[*ast.FuncDecl]*funcOrigins
	reportedPos      map[token.Pos]bool
	reportedHelperSk map[*ast.FuncDecl]bool
	declCache        map[declCacheKey]testSignals
	helperHasFuncSig map[*ast.FuncDecl]bool
	triggers         map[*ast.FuncDecl]*declTriggers
	cursors          map[*ast.FuncDecl]inspector.Cursor // body of each function
	searches         int                                // tests searched by canReport
}

func (p *pkgContext) declOrigins(decl *ast.FuncDecl) *funcOrigins {
	if o := p.originsByDecl[decl]; o != nil {
		return o
	}
	o := collectFuncOrigins(p.pass, decl.Body)
	p.originsByDecl[decl] = o
	return o
}

func (p *pkgContext) hasFuncOrSliceSig(decl *ast.FuncDecl) bool {
	if cached, ok := p.helperHasFuncSig[decl]; ok {
		return cached
	}
	checkFields := func(fl *ast.FieldList) bool {
		if fl == nil {
			return false
		}
		for _, f := range fl.List {
			if tv, ok := p.pass.TypesInfo.Types[f.Type]; ok && isFuncOrFuncSliceType(tv.Type) {
				return true
			}
			for _, id := range f.Names {
				if obj := p.pass.TypesInfo.Defs[id]; obj != nil && isFuncOrFuncSliceType(obj.Type()) {
					return true
				}
			}
		}
		return false
	}
	res := checkFields(decl.Recv) || checkFields(decl.Type.Params) || checkFields(decl.Type.Results)
	p.helperHasFuncSig[decl] = res
	return res
}

func run(pass *analysis.Pass) (any, error) {
	if !slices.ContainsFunc(pass.Files, func(f *ast.File) bool { return astutil.IsTestFile(pass, f) }) {
		return nil, nil
	}
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	pctx := &pkgContext{
		pass:             pass,
		inBubble:         bubble.Checker(pass, insp),
		helpers:          map[types.Object]*ast.FuncDecl{},
		originsByDecl:    map[*ast.FuncDecl]*funcOrigins{},
		reportedPos:      map[token.Pos]bool{},
		reportedHelperSk: map[*ast.FuncDecl]bool{},
		declCache:        map[declCacheKey]testSignals{},
		helperHasFuncSig: map[*ast.FuncDecl]bool{},
		triggers:         map[*ast.FuncDecl]*declTriggers{},
		cursors:          map[*ast.FuncDecl]inspector.Cursor{},
	}

	var testFuncs []*ast.FuncDecl
	astutil.PreorderFiles(pass, insp, true, []ast.Node{(*ast.FuncDecl)(nil)}, func(c inspector.Cursor) {
		fn := c.Node().(*ast.FuncDecl)
		if fn.Body == nil {
			return
		}
		if isTestFunc(pass, fn) {
			testFuncs = append(testFuncs, fn)
		} else if isNonHelperTestDecl(fn) {
			return
		} else if obj := pass.TypesInfo.Defs[fn.Name]; obj != nil {
			pctx.helpers[obj] = fn
		}
		pctx.cursors[fn] = c.ChildAt(edge.FuncDecl_Body, -1)
	})

	for _, fn := range testFuncs {
		if !pctx.canReport(fn) {
			continue
		}
		reportTestSignals(pass, fn, checkTestFunc(pctx, fn))
	}
	return nil, nil
}

func isNonHelperTestDecl(fn *ast.FuncDecl) bool {
	if fn.Recv != nil {
		return false
	}
	name := fn.Name.Name
	return name == "TestMain" ||
		strings.HasPrefix(name, "Benchmark") ||
		strings.HasPrefix(name, "Fuzz") ||
		strings.HasPrefix(name, "Example") ||
		strings.HasPrefix(name, "Test")
}

// --- Unified callables & flow-sensitive state ---

type originFlags uint8

const (
	flagWallTime originFlags = 1 << iota
	flagWallDur
	flagEnv
	flagScaleEnv
)

// callableVal represents either a closure literal, a package-local *_test.go
// helper (optionally with a bound receiver in env or isMethodExpr=true), or an
// unknown/non-literal function value (lit == nil && decl == nil).
type callableVal struct {
	lit          *ast.FuncLit
	decl         *ast.FuncDecl
	env          *wallState
	isMethodExpr bool
	inBubble     bool
	inPolling    bool
}

func (c callableVal) key() ast.Node {
	if c.lit != nil {
		return c.lit
	}
	if c.decl != nil {
		return c.decl
	}
	return nil
}

func (c callableVal) isUnknown() bool { return c.lit == nil && c.decl == nil }

func (c callableVal) clone() callableVal {
	if c.env != nil {
		c.env = c.env.clone()
	}
	return c
}

func cloneCallables(cvs []callableVal) []callableVal {
	if len(cvs) == 0 {
		return nil
	}
	out := make([]callableVal, len(cvs))
	for i, cv := range cvs {
		out[i] = cv.clone()
	}
	return out
}

func containsNilCallable(cvs []callableVal) bool {
	return slices.ContainsFunc(cvs, func(cv callableVal) bool { return cv.isUnknown() })
}

func mergeCallables(dst *[]callableVal, src []callableVal, isBranch bool) bool {
	changed := false
	for _, cv := range src {
		idx := slices.IndexFunc(*dst, func(cur callableVal) bool {
			return cur.lit == cv.lit && cur.decl == cv.decl && cur.isMethodExpr == cv.isMethodExpr
		})
		if idx < 0 {
			*dst = append(*dst, cv.clone())
			changed = true
			continue
		}
		if cv.isUnknown() {
			continue
		}
		cur := &(*dst)[idx]
		if cur.inBubble && !cv.inBubble {
			cur.inBubble = false
			changed = true
		}
		if cur.inPolling && !cv.inPolling {
			cur.inPolling = false
			changed = true
		}
		if isBranch {
			switch {
			case cur.env != nil && cv.env != nil:
				if cur.env.mergeBranchFrom(cv.env) {
					changed = true
				}
			case cur.env == nil && cv.env != nil:
				env := newWallState()
				env.mergeBranchFrom(cv.env)
				cur.env = env
				changed = true
			case cur.env != nil && cv.env == nil:
				if cur.env.mergeBranchFrom(newWallState()) {
					changed = true
				}
			}
		} else if cv.env != nil {
			if cur.env == nil {
				cur.env = cv.env.clone()
				changed = true
			} else if cur.env.mergeFrom(cv.env) {
				changed = true
			}
		}
	}
	return changed
}

func trimEnvDepth(w *wallState, depth int) {
	if w == nil || len(w.callables) == 0 {
		return
	}
	w.own()
	for _, cvs := range w.callables {
		for i := range cvs {
			if cvs[i].env == nil {
				continue
			}
			if depth <= 0 {
				cvs[i].env = nil
			} else {
				trimEnvDepth(cvs[i].env, depth-1)
			}
		}
	}
}

func attachEnvToCallables(cvs []callableVal, ownerPos, ownerEnd token.Pos, ownedEnv *wallState) {
	for i := range cvs {
		if cvs[i].env != nil && len(cvs[i].env.callables) > 0 {
			cvs[i].env.own()
			for _, nested := range cvs[i].env.callables {
				attachEnvToCallables(nested, ownerPos, ownerEnd, ownedEnv)
			}
		}
		if lit := cvs[i].lit; lit != nil && lit.Pos() >= ownerPos && lit.Pos() < ownerEnd {
			cl := ownedEnv.clone()
			if cvs[i].env == nil {
				cvs[i].env = cl
			} else {
				cvs[i].env.mergeFrom(cl)
			}
		}
		trimEnvDepth(cvs[i].env, maxClosureEnvDepth-1)
	}
}

func visitCallableLits(cvs []callableVal, fn func(*ast.FuncLit)) {
	for _, cv := range cvs {
		if cv.lit != nil {
			fn(cv.lit)
		}
		if cv.env != nil {
			for _, nested := range cv.env.callables {
				visitCallableLits(nested, fn)
			}
		}
	}
}

func mergeReturnSlots(dst *[][]callableVal, src [][]callableVal) {
	if len(src) == 0 {
		return
	}
	if len(src) > len(*dst) {
		out := make([][]callableVal, len(src))
		copy(out, *dst)
		*dst = out
	}
	for i, slot := range src {
		if len(slot) > 0 {
			mergeCallables(&(*dst)[i], slot, false)
		}
	}
}

func isFuncTypeExpr(pass *analysis.Pass, expr ast.Expr) bool {
	if tv, ok := pass.TypesInfo.Types[expr]; ok && tv.Type != nil {
		_, isSig := tv.Type.Underlying().(*types.Signature)
		return isSig
	}
	return false
}

func isFuncOrFuncSliceExpr(pass *analysis.Pass, expr ast.Expr) bool {
	if tv, ok := pass.TypesInfo.Types[expr]; ok && tv.Type != nil {
		return isFuncOrFuncSliceType(tv.Type)
	}
	return false
}

func funcConversionArg(pass *analysis.Pass, expr ast.Expr) ast.Expr {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || len(call.Args) != 1 || call.Ellipsis.IsValid() {
		return nil
	}
	if tv, ok := pass.TypesInfo.Types[call.Fun]; ok && tv.IsType() && isFuncOrFuncSliceType(tv.Type) {
		return call.Args[0]
	}
	return nil
}

func isFuncOrFuncSliceType(typ types.Type) bool {
	if typ == nil {
		return false
	}
	switch u := typ.Underlying().(type) {
	case *types.Signature:
		return true
	case *types.Slice:
		_, ok := u.Elem().Underlying().(*types.Signature)
		return ok
	}
	return false
}

func paramFieldObjs(pass *analysis.Pass, params *ast.FieldList) (objs []types.Object, variadic bool) {
	if params == nil {
		return nil, false
	}
	for i, field := range params.List {
		if i == len(params.List)-1 {
			_, variadic = field.Type.(*ast.Ellipsis)
		}
		for j := range max(len(field.Names), 1) {
			var obj types.Object
			if j < len(field.Names) && field.Names[j].Name != "_" {
				obj = pass.TypesInfo.Defs[field.Names[j]]
			}
			objs = append(objs, obj)
		}
	}
	return objs, variadic
}

func namedResultObjs(pass *analysis.Pass, results *ast.FieldList) []types.Object {
	if results == nil {
		return nil
	}
	var objs []types.Object
	for _, field := range results.List {
		for _, name := range field.Names {
			if name.Name == "_" {
				objs = append(objs, nil)
			} else {
				objs = append(objs, pass.TypesInfo.Defs[name])
			}
		}
	}
	return objs
}

type argOrigin struct {
	flags      originFlags
	callables  []callableVal
	testTarget types.Object
}

type deferredCall struct {
	callables   []callableVal
	inBubble    bool
	inPolling   bool
	stack       []ast.Node
	conditional bool
	chain       []ast.Node
	args        []argOrigin
}

type uncalledClosure struct {
	lit      *ast.FuncLit
	defState *wallState
	stack    []ast.Node
}

type controlTarget struct {
	label         string
	isLoop        bool
	continueState *wallState
	hasContinue   bool
	breakState    *wallState
	hasBreak      bool
}

type parallelSubtest struct {
	cv          callableVal
	stack       []ast.Node
	callState   *wallState
	inBubble    bool
	inPolling   bool
	conditional bool
}

type invScope struct {
	fnNode              ast.Node
	decl                *ast.FuncDecl
	closureEnv          *wallState
	testObj             types.Object
	resultObjs          []types.Object
	isSubtest           bool
	conditional         bool
	canPausePass1       bool
	pausedPass1         bool
	parallelUncond      bool
	parallelSyncState   *wallState
	parallelPostState   *wallState
	parallelResumeState *wallState
	parallelSubtests    []parallelSubtest
	postWritten         map[types.Object]bool
	deferred            []deferredCall
	cleanups            []deferredCall
	returnState         *wallState
	hasReturn           bool
	returns             [][]callableVal
	returnedLitSet      map[*ast.FuncLit]bool
	gotoStates          map[string]*wallState
	uncalledClosures    []uncalledClosure
}

func newInvScope(fnNode ast.Node, decl *ast.FuncDecl, testObj types.Object, resultObjs []types.Object, isSubtest, conditional bool) *invScope {
	return &invScope{
		fnNode:         fnNode,
		decl:           decl,
		testObj:        testObj,
		resultObjs:     resultObjs,
		isSubtest:      isSubtest,
		conditional:    conditional,
		returnState:    newWallState(),
		returnedLitSet: map[*ast.FuncLit]bool{},
		gotoStates:     map[string]*wallState{},
	}
}

type funcChecker struct {
	pctx              *pkgContext
	pass              *analysis.Pass
	rootDecl          *ast.FuncDecl
	curDecl           *ast.FuncDecl
	fnBody            *ast.BlockStmt
	inBubble          func(ast.Node) bool
	origins           *funcOrigins
	reportedSQLConsts map[*types.Const]bool
	hasEnvSkip        bool
	hasScaleEnvSkip   bool
	scaleEnvSkipPos   token.Pos
	hasTimedMeasure   bool
	reporting         bool
	simulating        bool
	inUncalled        bool
	draining          bool
	drainChain        []ast.Node
	simScopeFloor     int
	branchDepth       int
	bubbleDepth       int
	pollingDepth      int
	stack             []ast.Node
	targets           []*controlTarget
	scopes            []*invScope
	invokedLits       map[*ast.FuncLit]bool
	activeCallables   map[ast.Node]bool
	uncalledQueued    map[*ast.FuncLit]bool
	returnedLitKept   map[*ast.FuncLit]bool
	callReturns       map[*ast.CallExpr][][]callableVal
	// A settled loop iteration can stand in for the walk after it unless a
	// second walk could differ. unrepeatable counts the events that make it so.
	unrepeatable    int
	returnSeq       int                   // counts writes to callReturns
	returnWritten   map[*ast.CallExpr]int // returnSeq of the last write
	iterReturnStart int                   // returnSeq when the current iteration began
}

func (fc *funcChecker) setCallReturns(call *ast.CallExpr, slots [][]callableVal) {
	fc.returnSeq++
	fc.returnWritten[call] = fc.returnSeq
	fc.callReturns[call] = slots
}

// getCallReturns returns what the last captured walk of call returned. A value
// from before the current iteration may be replaced later in it, so a second
// walk could read another one.
func (fc *funcChecker) getCallReturns(call *ast.CallExpr) [][]callableVal {
	if fc.returnWritten[call] <= fc.iterReturnStart && fc.mayReturnFuncs(call) {
		fc.unrepeatable++
	}
	return fc.callReturns[call]
}

func (fc *funcChecker) mayReturnFuncs(call *ast.CallExpr) bool {
	typ := fc.pass.TypesInfo.TypeOf(call)
	if tuple, ok := typ.(*types.Tuple); ok {
		for v := range tuple.Variables() {
			if isFuncOrFuncSliceType(v.Type()) {
				return true
			}
		}
		return false
	}
	return isFuncOrFuncSliceType(typ)
}

func (fc *funcChecker) markReturnedCallables(cvs []callableVal, kept bool) {
	visitCallableLits(cvs, func(lit *ast.FuncLit) {
		if kept || !fc.returnedLitKept[lit] {
			fc.returnedLitKept[lit] = kept
		}
	})
}

func (fc *funcChecker) markCallReturns(e ast.Expr, kept bool) {
	if call, ok := ast.Unparen(e).(*ast.CallExpr); ok {
		for _, slot := range fc.getCallReturns(call) {
			fc.markReturnedCallables(slot, kept)
		}
	}
}

type testSignals struct {
	hasEnvSkip      bool
	scaleEnvSkipPos token.Pos
	hasTimedMeasure bool
}

func checkTestFunc(pctx *pkgContext, fn *ast.FuncDecl) testSignals {
	fc := &funcChecker{
		pctx:              pctx,
		pass:              pctx.pass,
		rootDecl:          fn,
		curDecl:           fn,
		fnBody:            fn.Body,
		inBubble:          pctx.inBubble,
		origins:           pctx.declOrigins(fn),
		reportedSQLConsts: map[*types.Const]bool{},
		reporting:         true,
		invokedLits:       map[*ast.FuncLit]bool{},
		activeCallables:   map[ast.Node]bool{},
		uncalledQueued:    map[*ast.FuncLit]bool{},
		returnedLitKept:   map[*ast.FuncLit]bool{},
		callReturns:       map[*ast.CallExpr][][]callableVal{},
		returnWritten:     map[*ast.CallExpr]int{},
	}
	state := newWallState()
	scope := newInvScope(fn, nil, testingParamObj(pctx.pass, fn.Type.Params), namedResultObjs(pctx.pass, fn.Type.Results), false, false)
	fc.scopes = append(fc.scopes, scope)
	fallsThrough := fc.walkBlock(fn.Body, state)
	fc.finishScope(scope, state, fallsThrough)
	fc.scopes = fc.scopes[:len(fc.scopes)-1]

	return testSignals{
		hasEnvSkip:      fc.hasEnvSkip,
		scaleEnvSkipPos: fc.scaleEnvSkipPos,
		hasTimedMeasure: fc.hasTimedMeasure,
	}
}

func reportTestSignals(pass *analysis.Pass, fn *ast.FuncDecl, sig testSignals) {
	switch {
	case isScaleDrillName(fn.Name.Name) && sig.hasEnvSkip:
		pass.Reportf(fn.Name.Pos(), "%s looks like an env-gated scale or performance drill in a Test function; move it to func Benchmark*", fn.Name.Name)
	case sig.scaleEnvSkipPos.IsValid():
		pass.Reportf(sig.scaleEnvSkipPos, "%s skips on a scale/volume environment variable in a Test function; move it to func Benchmark*", fn.Name.Name)
	case isScaleDrillName(fn.Name.Name) && sig.hasTimedMeasure:
		pass.Reportf(fn.Name.Pos(), "%s measures wall-clock duration in a scale or performance Test function; move it to func Benchmark*", fn.Name.Name)
	}
}

func (fc *funcChecker) isPausedPass1() bool {
	return slices.ContainsFunc(fc.scopes, func(sc *invScope) bool { return sc.pausedPass1 })
}

func (fc *funcChecker) inSubtestScope() bool {
	return slices.ContainsFunc(fc.scopes, func(sc *invScope) bool { return sc.isSubtest })
}

func (fc *funcChecker) enclosingTestScope() *invScope {
	for i := len(fc.scopes) - 2; i >= 0; i-- {
		if fc.scopes[i].testObj != nil || i == 0 {
			return fc.scopes[i]
		}
	}
	return nil
}

func (fc *funcChecker) inCallbackCtx(inBubble, inPolling bool, fn func()) {
	if inBubble {
		fc.bubbleDepth++
	}
	if inPolling {
		fc.pollingDepth++
	}
	fn()
	if inPolling {
		fc.pollingDepth--
	}
	if inBubble {
		fc.bubbleDepth--
	}
}

func (fc *funcChecker) withBranch(cond bool, fn func()) {
	if cond {
		fc.branchDepth++
	}
	fn()
	if cond {
		fc.branchDepth--
	}
}

func (fc *funcChecker) finishScope(scope *invScope, fallthroughState *wallState, fallsThrough bool) *wallState {
	if fc.isPausedPass1() {
		if scope.parallelSyncState != nil {
			return scope.parallelSyncState
		}
		return fallthroughState
	}
	exitState := newWallState()
	if fallsThrough {
		exitState.mergeFrom(fallthroughState)
	}
	if scope.hasReturn {
		exitState.mergeFrom(scope.returnState)
	}

	runQueued := func(queue *[]deferredCall, st *wallState) {
		savedDraining, savedChain := fc.draining, fc.drainChain
		fc.draining = true
		for len(*queue) > 0 {
			d := (*queue)[len(*queue)-1]
			*queue = (*queue)[:len(*queue)-1]
			pending := make([]callableVal, 0, len(d.callables))
			hasReal := false
			for _, cv := range d.callables {
				k := cv.key()
				if k != nil && slices.Contains(d.chain, k) {
					continue
				}
				if k != nil {
					hasReal = true
				}
				pending = append(pending, cv)
			}
			if !hasReal {
				continue
			}
			fc.drainChain = d.chain
			fc.inCallbackCtx(d.inBubble, d.inPolling, func() {
				if d.conditional {
					defState := st.clone()
					fc.withBranch(true, func() { fc.invokeCallableSet(pending, d.stack, defState, false, false, d.args) })
					st.mergeFrom(defState)
				} else {
					fc.invokeCallableSet(pending, d.stack, st, false, false, d.args)
				}
			})
		}
		fc.drainChain, fc.draining = savedChain, savedDraining
	}

	runQueued(&scope.deferred, exitState)
	if len(scope.resultObjs) > 0 && scope.hasReturn {
		namedSlots := make([][]callableVal, len(scope.resultObjs))
		for i, obj := range scope.resultObjs {
			if obj == nil {
				continue
			}
			for _, cv := range exitState.callables[obj] {
				if !cv.isUnknown() {
					mergeCallables(&namedSlots[i], []callableVal{cv}, false)
					visitCallableLits([]callableVal{cv}, func(lit *ast.FuncLit) { scope.returnedLitSet[lit] = true })
				}
			}
		}
		mergeReturnSlots(&scope.returns, namedSlots)
	}
	if len(scope.parallelSubtests) > 0 {
		parentFinal := exitState.clone()
		savedDraining, savedChain := fc.draining, fc.drainChain
		fc.draining = true
		for len(scope.parallelSubtests) > 0 {
			ps := scope.parallelSubtests[0]
			scope.parallelSubtests = scope.parallelSubtests[1:]
			k := ps.cv.key()
			if k == nil || ps.callState == nil || slices.Contains(savedChain, k) {
				continue
			}
			fc.drainChain = savedChain
			fc.inCallbackCtx(ps.inBubble, ps.inPolling, func() {
				resumeState := ps.callState.clone()
				fc.withBranch(ps.conditional, func() {
					fc.invokeCallableWithResume(ps.cv, ps.stack, resumeState, true, true, nil, parentFinal)
				})
			})
		}
		fc.drainChain, fc.draining = savedChain, savedDraining
	}
	if scope.parallelPostState != nil {
		exitState.mergeFrom(scope.parallelPostState)
	}
	runQueued(&scope.cleanups, exitState)

	origExit := exitState.clone()
	savedUncalled := fc.inUncalled
	fc.inUncalled = true
	for len(scope.uncalledClosures) > 0 {
		u := scope.uncalledClosures[0]
		scope.uncalledClosures = scope.uncalledClosures[1:]
		if fc.invokedLits[u.lit] {
			continue
		}
		if scope.returnedLitSet[u.lit] {
			// Named helpers return closures on demand to callers; uninvoked
			// returned closures from helpers stay quiet unless called.
			if scope.decl != nil {
				continue
			}
			if len(fc.scopes) > 1 {
				parent := fc.scopes[len(fc.scopes)-2]
				bubbled := u
				bubbled.defState = u.defState.clone()
				bubbled.defState.mergeFrom(origExit)
				parent.uncalledClosures = append(parent.uncalledClosures, bubbled)
				continue
			}
		}
		if kept, seen := fc.returnedLitKept[u.lit]; seen && !kept {
			continue
		}
		merged := u.defState.clone()
		merged.mergeFrom(origExit)
		fc.invokeCallable(callableVal{lit: u.lit}, u.stack, merged, false, false, nil)
		runQueued(&scope.cleanups, merged)
	}
	fc.inUncalled = savedUncalled

	if scope.parallelSyncState != nil {
		if scope.parallelUncond {
			if len(scope.postWritten) > 0 || scope.parallelPostState != nil {
				if parent := fc.enclosingTestScope(); parent != nil {
					if parent.parallelPostState == nil {
						parent.parallelPostState = newWallState()
					}
					filtered := exitState.clone()
					filtered.retain(func(obj types.Object) bool {
						return scope.postWritten[obj] || scope.parallelPostState.hasObj(obj)
					})
					parent.parallelPostState.mergeFrom(filtered)
				}
			}
			return scope.parallelSyncState
		}
		return mergeBranches(scope.parallelSyncState, exitState)
	}
	return exitState
}

func (fc *funcChecker) reportf(pos token.Pos, format string, args ...any) {
	if !fc.reporting || fc.pctx.reportedPos[pos] {
		return
	}
	fc.pctx.reportedPos[pos] = true
	fc.pass.Reportf(pos, format, args...)
}

// wallState is copied at every branch, call and closure, and most copies are
// only read. Copies therefore share their maps until one of them changes:
// every method that writes the maps calls own first.
type wallState struct {
	*wallMaps
	shared bool // another wallState may use the same maps
}

type wallMaps struct {
	origins     map[types.Object]originFlags
	callables   map[types.Object][]callableVal
	testAliases map[types.Object]types.Object
}

func newWallState() *wallState {
	return &wallState{wallMaps: &wallMaps{
		origins:     map[types.Object]originFlags{},
		callables:   map[types.Object][]callableVal{},
		testAliases: map[types.Object]types.Object{},
	}}
}

func (w *wallState) clone() *wallState {
	w.shared = true
	return &wallState{wallMaps: w.wallMaps, shared: true}
}

// own gives w its own maps before a write.
func (w *wallState) own() {
	if !w.shared {
		return
	}
	cl := make(map[types.Object][]callableVal, len(w.callables))
	for k, v := range w.callables {
		cl[k] = cloneCallables(v)
	}
	w.wallMaps = &wallMaps{
		origins:     maps.Clone(w.origins),
		callables:   cl,
		testAliases: maps.Clone(w.testAliases),
	}
	w.shared = false
}

func (w *wallState) setOrigin(obj types.Object, f originFlags) {
	if cur, ok := w.origins[obj]; !ok || cur != f {
		w.own()
		w.origins[obj] = f
	}
}

func (w *wallState) clearOrigin(obj types.Object) {
	if _, ok := w.origins[obj]; ok {
		w.own()
		delete(w.origins, obj)
	}
}

func (w *wallState) setTestAlias(obj, target types.Object) {
	if cur, ok := w.testAliases[obj]; !ok || cur != target {
		w.own()
		w.testAliases[obj] = target
	}
}

// hasEmptyCallables reports whether a tracked variable has no callable at all,
// which merging turns into an unknown callable.
func (w *wallState) hasEmptyCallables() bool {
	for _, cvs := range w.callables {
		if len(cvs) == 0 {
			return true
		}
	}
	return false
}

func (w *wallState) empty() bool {
	return w == nil || (len(w.origins) == 0 && len(w.callables) == 0 && len(w.testAliases) == 0)
}

func (w *wallState) overrideFrom(other *wallState) {
	if other == nil || other.empty() {
		return
	}
	w.retain(func(obj types.Object) bool { return !other.hasObj(obj) })
	w.mergeFrom(other)
}

func (w *wallState) mergeFrom(other *wallState) bool {
	if w.wallMaps == other.wallMaps && !w.hasEmptyCallables() {
		return false // merging a state into itself changes nothing
	}
	changed := false
	for obj, f := range other.origins {
		if nf := w.origins[obj] | f; nf != w.origins[obj] {
			w.setOrigin(obj, nf)
			changed = true
		}
	}
	if len(other.callables) > 0 {
		w.own()
	}
	for obj, cvs := range other.callables {
		cur := w.callables[obj]
		if mergeCallables(&cur, cvs, false) {
			w.callables[obj] = cur
			changed = true
		}
	}
	for obj, target := range other.testAliases {
		cur, exists := w.testAliases[obj]
		if !exists {
			w.setTestAlias(obj, target)
			changed = true
		} else if cur != target && cur != nil {
			w.setTestAlias(obj, nil)
			changed = true
		}
	}
	return changed
}

func (w *wallState) hasObj(obj types.Object) bool {
	if w == nil {
		return false
	}
	if w.origins[obj] != 0 {
		return true
	}
	if _, ok := w.callables[obj]; ok {
		return true
	}
	_, ok := w.testAliases[obj]
	return ok
}

func (w *wallState) hasPkgVar() bool {
	if w == nil {
		return false
	}
	for obj, f := range w.origins {
		if f != 0 && astutil.IsPackageVar(obj) {
			return true
		}
	}
	for obj := range w.callables {
		if astutil.IsPackageVar(obj) {
			return true
		}
	}
	for obj := range w.testAliases {
		if astutil.IsPackageVar(obj) {
			return true
		}
	}
	return false
}

func (w *wallState) retain(keep func(types.Object) bool) {
	w.own()
	maps.DeleteFunc(w.origins, func(obj types.Object, _ originFlags) bool { return !keep(obj) })
	maps.DeleteFunc(w.callables, func(obj types.Object, _ []callableVal) bool { return !keep(obj) })
	maps.DeleteFunc(w.testAliases, func(obj types.Object, _ types.Object) bool { return !keep(obj) })
}

func (w *wallState) assignCallables(obj types.Object, cvs []callableVal) {
	if len(cvs) > 0 {
		w.own()
		w.callables[obj] = cloneCallables(cvs)
	} else if _, had := w.callables[obj]; had {
		w.own()
		w.callables[obj] = []callableVal{{}}
	}
}

func (w *wallState) mergeBranchFrom(other *wallState) bool {
	if w.wallMaps == other.wallMaps && !w.hasEmptyCallables() {
		return false // merging a state into itself changes nothing
	}
	changed := false
	if len(other.callables) > 0 || len(w.callables) > 0 {
		w.own()
	}
	for obj := range other.callables {
		if len(w.callables[obj]) == 0 {
			w.callables[obj] = []callableVal{{}}
			changed = true
		}
	}
	for obj := range w.callables {
		if len(other.callables[obj]) == 0 && !containsNilCallable(w.callables[obj]) {
			w.callables[obj] = append(w.callables[obj], callableVal{})
			changed = true
		}
	}
	for obj, cvs := range other.callables {
		cur := w.callables[obj]
		if mergeCallables(&cur, cvs, true) {
			w.callables[obj] = cur
			changed = true
		}
	}
	for obj, target := range w.testAliases {
		if target != nil {
			if otherTarget, exists := other.testAliases[obj]; !exists || otherTarget != target {
				w.setTestAlias(obj, nil)
				changed = true
			}
		}
	}
	for obj, f := range other.origins {
		if nf := w.origins[obj] | f; nf != w.origins[obj] {
			w.setOrigin(obj, nf)
			changed = true
		}
	}
	for obj, target := range other.testAliases {
		cur, exists := w.testAliases[obj]
		if !exists {
			w.setTestAlias(obj, target)
			changed = true
		} else if cur != target && cur != nil {
			w.setTestAlias(obj, nil)
			changed = true
		}
	}
	return changed
}

func mergeBranches(a, b *wallState) *wallState {
	out := a.clone()
	out.mergeBranchFrom(b)
	return out
}

func joinState(acc, s *wallState) *wallState {
	if acc == nil {
		return s.clone()
	}
	return mergeBranches(acc, s)
}

func (w *wallState) setFrom(other *wallState) {
	other.shared = true
	w.wallMaps, w.shared = other.wallMaps, true
}

func (fc *funcChecker) push(n ast.Node) { fc.stack = append(fc.stack, n) }
func (fc *funcChecker) pop()            { fc.stack = fc.stack[:len(fc.stack)-1] }

func (fc *funcChecker) walkBlock(blk *ast.BlockStmt, state *wallState) bool {
	if blk == nil {
		return true
	}
	fc.push(blk)
	fallsThrough := fc.walkStmtList(blk.List, state)
	fc.pop()
	return fallsThrough
}

func (fc *funcChecker) walkStmtList(list []ast.Stmt, state *wallState) bool {
	fallsThrough := true
	cur := state
	for _, stmt := range list {
		if fc.isPausedPass1() {
			return false
		}
		if !fallsThrough {
			if ls, ok := stmt.(*ast.LabeledStmt); ok && len(fc.scopes) > 0 {
				if gs := fc.scopes[len(fc.scopes)-1].gotoStates[ls.Label.Name]; gs != nil {
					fallsThrough = true
					state.setFrom(gs.clone())
					cur = state
				}
			}
		}
		if !fc.walkStmt(stmt, cur, "") && fallsThrough {
			fallsThrough = false
			cur = newWallState()
		}
		if fc.isPausedPass1() {
			return false
		}
	}
	return fallsThrough
}

func (fc *funcChecker) walkStmt(stmt ast.Stmt, state *wallState, label string) bool {
	if stmt == nil {
		return true
	}
	switch s := stmt.(type) {
	case *ast.BlockStmt:
		return fc.walkBlock(s, state)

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
					fc.walkExpr(val, state, true)
				}
				fc.applyValueSpec(vs, state)
				fc.pop()
			}
			fc.pop()
		}
		fc.pop()
		return true

	case *ast.AssignStmt:
		fc.push(s)
		for _, lhs := range s.Lhs {
			if _, isID := ast.Unparen(lhs).(*ast.Ident); !isID {
				fc.walkExpr(lhs, state, false)
			}
		}
		deferRHS := s.Tok == token.ASSIGN || s.Tok == token.DEFINE
		for _, rhs := range s.Rhs {
			fc.walkExpr(rhs, state, deferRHS)
		}
		fc.applyAssign(s, state)
		fc.pop()
		return true

	case *ast.IfStmt:
		fc.push(s)
		fc.walkStmt(s.Init, state, "")
		if fc.reporting && fc.isEnvGatedSkip(s, state) {
			fc.hasEnvSkip = true
			if fc.exprUsesScaleEnv(s.Cond, state) {
				if fc.curDecl != fc.rootDecl {
					if !fc.pctx.reportedHelperSk[fc.curDecl] {
						fc.pctx.reportedHelperSk[fc.curDecl] = true
						fc.reportf(s.Pos(), "%s skips on a scale/volume environment variable in a Test helper; move it to func Benchmark*", fc.curDecl.Name.Name)
					}
				} else if !fc.hasScaleEnvSkip {
					fc.hasScaleEnvSkip = true
					fc.scaleEnvSkipPos = s.Pos()
				}
			}
		}
		fc.walkExpr(s.Cond, state, false)
		fc.branchDepth++
		thenState := state.clone()
		thenFalls := fc.walkBlock(s.Body, thenState)
		elseState := state.clone()
		elseFalls := true
		if s.Else != nil {
			elseFalls = fc.walkStmt(s.Else, elseState, "")
		}
		fc.branchDepth--
		switch {
		case thenFalls && elseFalls:
			state.setFrom(mergeBranches(thenState, elseState))
		case thenFalls:
			state.setFrom(thenState)
		case elseFalls:
			state.setFrom(elseState)
		}
		fc.pop()
		return thenFalls || elseFalls

	case *ast.ForStmt:
		fc.push(s)
		curFunc := fc.currentFuncLit()
		exitsFirst := bodyAlwaysExitsFirstIter(fc.pass, s.Body, label)
		boundExpr, boundVal, iters, hasConstIters := constantForLoopIterations(fc.pass, s, fc.origins, curFunc)
		if fc.reporting && hasConstIters && !exitsFirst && iters >= largeLoopBound && !isByteOrSizeLoop(fc.pass, boundExpr, boundVal, s.Body) {
			fc.reportf(s.Pos(), "loop runs %d iterations in a Test function; use injectable small page/batch sizes in Test* or move to func Benchmark*", iters)
		}
		fc.walkStmt(s.Init, state, "")
		infinite := s.Cond == nil || isConstTrue(fc.pass, s.Cond)
		nonEmpty := infinite || (hasConstIters && iters > 0)
		singleIter := (hasConstIters && iters == 1) || exitsFirst
		var onContinue func(*wallState)
		if s.Post != nil {
			onContinue = func(st *wallState) { fc.walkStmt(s.Post, st, "") }
		}
		fallsThrough := fc.walkLoop(label, infinite, nonEmpty, singleIter, onContinue, func(st *wallState) bool {
			fc.walkExpr(s.Cond, st, false)
			if !fc.walkBlock(s.Body, st) {
				return false
			}
			fc.walkStmt(s.Post, st, "")
			return true
		}, state)
		fc.pop()
		return fallsThrough

	case *ast.RangeStmt:
		fc.push(s)
		curFunc := fc.currentFuncLit()
		exitsFirst := bodyAlwaysExitsFirstIter(fc.pass, s.Body, label)
		if fc.reporting && !exitsFirst {
			if bound, ok := fc.origins.resolveInt64(s.X, curFunc); ok && bound >= largeLoopBound && !isByteOrSizeLoop(fc.pass, s.X, bound, s.Body) {
				fc.reportf(s.Pos(), "range over %d in a Test function; use injectable small page/batch sizes in Test* or move to func Benchmark*", bound)
			}
		}
		var rangeCallables []callableVal
		if isFuncTypeExpr(fc.pass, s.X) {
			// Go 1.23 range-over-func invokes s.X directly as an iterator.
			fc.walkExpr(s.X, state, true)
			fc.invokeAsyncCallables(fc.resolveCallables(s.X, state), false, false, state, nil)
		} else {
			fc.walkExpr(s.X, state, true)
			rangeCallables = fc.resolveCallables(s.X, state)
		}
		nonEmpty, singleIter := rangeLoopCardinality(s.X, fc.origins, curFunc)
		if exitsFirst {
			singleIter = true
		}
		fallsThrough := fc.walkLoop(label, false, nonEmpty, singleIter, nil, func(st *wallState) bool {
			fc.clearIdent(s.Key, st)
			fc.clearIdent(s.Value, st)
			if obj := fc.identObj(s.Value); obj != nil && isFuncOrFuncSliceType(obj.Type()) && len(rangeCallables) > 0 {
				st.own()
				st.callables[obj] = cloneCallables(rangeCallables)
			}
			return fc.walkBlock(s.Body, st)
		}, state)
		fc.pop()
		return fallsThrough

	case *ast.SwitchStmt:
		fc.push(s)
		fc.walkStmt(s.Init, state, "")
		fc.walkExpr(s.Tag, state, false)
		falls := fc.walkSwitchBody(label, s.Body, state, false)
		fc.pop()
		return falls

	case *ast.TypeSwitchStmt:
		fc.push(s)
		fc.walkStmt(s.Init, state, "")
		fc.walkStmt(s.Assign, state, "")
		falls := fc.walkSwitchBody(label, s.Body, state, false)
		fc.pop()
		return falls

	case *ast.SelectStmt:
		fc.push(s)
		falls := fc.walkSwitchBody(label, s.Body, state, true)
		fc.pop()
		return falls

	case *ast.LabeledStmt:
		fc.push(s)
		if len(fc.scopes) > 0 {
			if gs := fc.scopes[len(fc.scopes)-1].gotoStates[s.Label.Name]; gs != nil {
				state.mergeFrom(gs)
			}
		}
		falls := fc.walkStmt(s.Stmt, state, s.Label.Name)
		fc.pop()
		return falls

	case *ast.ExprStmt:
		fc.push(s)
		if call, ok := ast.Unparen(s.X).(*ast.CallExpr); ok {
			fc.push(call)
			fc.walkCallExpr(call, state, false, true)
			fc.pop()
		} else {
			fc.walkExpr(s.X, state, false)
		}
		fc.pop()
		if call, ok := ast.Unparen(s.X).(*ast.CallExpr); ok && isTerminatingCall(fc.pass, call) {
			fc.recordReturn(state)
			return false
		}
		return true

	case *ast.GoStmt:
		fc.push(s)
		fc.walkDeferredOrGoCall(s.Call, state, false)
		fc.pop()
		return true

	case *ast.DeferStmt:
		fc.push(s)
		fc.walkDeferredOrGoCall(s.Call, state, true)
		fc.pop()
		return true

	case *ast.ReturnStmt:
		fc.push(s)
		if len(fc.scopes) > 0 {
			sc := fc.scopes[len(fc.scopes)-1]
			var resSlots [][]callableVal
			forwardedTuple := false
			if len(s.Results) == 1 {
				if call, ok := ast.Unparen(s.Results[0]).(*ast.CallExpr); ok {
					if tv, ok := fc.pass.TypesInfo.Types[s.Results[0]]; ok && tv.Type != nil {
						if tup, isTup := tv.Type.(*types.Tuple); isTup && tup.Len() > 1 {
							fc.push(call)
							fc.walkCallExpr(call, state, true, false)
							fc.pop()
							resSlots = fc.getCallReturns(call)
							forwardedTuple = true
						}
					}
				}
			}
			if !forwardedTuple {
				resSlots = make([][]callableVal, len(s.Results))
				for i, res := range s.Results {
					isFn := isFuncOrFuncSliceExpr(fc.pass, res)
					fc.walkExpr(res, state, isFn)
					if isFn {
						resSlots[i] = cloneCallables(fc.resolveCallables(res, state))
					}
				}
			}
			if len(sc.resultObjs) > 0 {
				if len(s.Results) > 0 {
					for i, obj := range sc.resultObjs {
						if obj == nil {
							continue
						}
						var slot []callableVal
						if i < len(resSlots) {
							slot = resSlots[i]
						}
						state.assignCallables(obj, slot)
					}
				}
			} else {
				mergeReturnSlots(&sc.returns, resSlots)
				for _, slot := range resSlots {
					visitCallableLits(slot, func(lit *ast.FuncLit) { sc.returnedLitSet[lit] = true })
				}
			}
		} else {
			for _, res := range s.Results {
				fc.walkExpr(res, state, false)
			}
		}
		fc.recordReturn(state)
		fc.pop()
		return false

	case *ast.SendStmt:
		fc.push(s)
		fc.walkExpr(s.Chan, state, false)
		fc.walkExpr(s.Value, state, false)
		fc.pop()
		return true

	case *ast.IncDecStmt:
		fc.push(s)
		fc.walkExpr(s.X, state, false)
		fc.pop()
		return true

	case *ast.BranchStmt:
		lbl := ""
		if s.Label != nil {
			lbl = s.Label.Name
		}
		switch s.Tok {
		case token.CONTINUE:
			if t := fc.findTarget(lbl, true); t != nil {
				t.continueState.mergeFrom(state)
				t.hasContinue = true
			}
			return false
		case token.BREAK:
			if t := fc.findTarget(lbl, false); t != nil {
				t.breakState.mergeFrom(state)
				t.hasBreak = true
			}
			return false
		case token.GOTO:
			fc.unrepeatable++ // its label was already passed in this walk
			if lbl != "" && len(fc.scopes) > 0 {
				sc := fc.scopes[len(fc.scopes)-1]
				if sc.gotoStates[lbl] == nil {
					sc.gotoStates[lbl] = newWallState()
				}
				sc.gotoStates[lbl].mergeFrom(state)
			}
			return false
		default:
			return true
		}
	}
	return true
}

func (fc *funcChecker) recordReturn(state *wallState) {
	if len(fc.scopes) == 0 {
		return
	}
	sc := fc.scopes[len(fc.scopes)-1]
	sc.returnState.mergeFrom(state)
	sc.hasReturn = true
}

func (fc *funcChecker) findTarget(label string, loopOnly bool) *controlTarget {
	for _, t := range slices.Backward(fc.targets) {
		if (!loopOnly || t.isLoop) && (label == "" || t.label == label) {
			return t
		}
	}
	return nil
}

func (fc *funcChecker) walkLoop(label string, infinite, nonEmpty, singleIter bool, onContinue func(*wallState), runIter func(*wallState) bool, state *wallState) bool {
	iterate := func(st *wallState) (*controlTarget, bool) {
		ct := &controlTarget{label: label, isLoop: true, continueState: newWallState(), breakState: newWallState()}
		fc.targets = append(fc.targets, ct)
		savedStart := fc.iterReturnStart
		fc.iterReturnStart = fc.returnSeq
		iterFalls := runIter(st)
		fc.targets = fc.targets[:len(fc.targets)-1]
		if ct.hasContinue && onContinue != nil {
			onContinue(ct.continueState)
		}
		fc.iterReturnStart = savedStart
		return ct, iterFalls
	}

	if !nonEmpty {
		fc.branchDepth++
		defer func() { fc.branchDepth-- }()
	}

	loopEntry := state.clone()
	checkedState, ct, iterFalls := loopEntry, &controlTarget{}, false
	settled := false // the last iteration equals the checked one
	if !singleIter {
		savedReporting, savedSim, savedFloor := fc.reporting, fc.simulating, fc.simScopeFloor
		fc.reporting, fc.simulating, fc.simScopeFloor = false, true, len(fc.scopes)
		for {
			before := fc.unrepeatable
			checkedState = loopEntry.clone()
			ct, iterFalls = iterate(checkedState)
			changed := (iterFalls && loopEntry.mergeBranchFrom(checkedState)) ||
				(ct.hasContinue && loopEntry.mergeBranchFrom(ct.continueState))
			if !changed {
				settled = savedSim && !savedReporting && fc.unrepeatable == before
				break
			}
		}
		fc.reporting, fc.simulating, fc.simScopeFloor = savedReporting, savedSim, savedFloor
	}

	if !settled {
		checkedState = loopEntry.clone()
		ct, iterFalls = iterate(checkedState)
	}
	if infinite && !ct.hasBreak {
		return false
	}
	var out *wallState
	if ct.hasBreak {
		out = joinState(out, ct.breakState)
	}
	if !nonEmpty {
		out = joinState(out, state)
	}
	if !infinite {
		if iterFalls {
			out = joinState(out, checkedState)
		}
		if ct.hasContinue {
			out = joinState(out, ct.continueState)
		}
	}
	if out == nil {
		return false
	}
	state.setFrom(out)
	return true
}

func (fc *funcChecker) walkSwitchBody(label string, body *ast.BlockStmt, state *wallState, isSelect bool) bool {
	if body == nil {
		return true
	}
	fc.push(body)
	ct := &controlTarget{label: label, breakState: newWallState()}
	fc.targets = append(fc.targets, ct)
	fc.branchDepth++

	var merged, carryFallthrough *wallState
	hasDefault := isSelect
	for _, stmt := range body.List {
		switch cc := stmt.(type) {
		case *ast.CaseClause:
			fc.push(cc)
			if cc.List == nil {
				hasDefault = true
			}
			for _, expr := range cc.List {
				fc.walkExpr(expr, state, false)
			}
			branch := state.clone()
			if carryFallthrough != nil {
				branch = mergeBranches(branch, carryFallthrough)
				carryFallthrough = nil
			}
			stmts := cc.Body
			hasFallthrough := false
			if n := len(stmts); n > 0 {
				if br, ok := stmts[n-1].(*ast.BranchStmt); ok && br.Tok == token.FALLTHROUGH {
					hasFallthrough = true
					stmts = stmts[:n-1]
				}
			}
			if fc.walkStmtList(stmts, branch) {
				if hasFallthrough {
					carryFallthrough = branch
				} else {
					merged = joinState(merged, branch)
				}
			}
			fc.pop()
		case *ast.CommClause:
			fc.push(cc)
			branch := state.clone()
			fc.walkStmt(cc.Comm, branch, "")
			if fc.walkStmtList(cc.Body, branch) {
				merged = joinState(merged, branch)
			}
			fc.pop()
		}
	}

	fc.branchDepth--
	fc.targets = fc.targets[:len(fc.targets)-1]
	if !hasDefault {
		merged = joinState(merged, state)
	}
	if ct.hasBreak {
		merged = joinState(merged, ct.breakState)
	}
	if isSelect && len(body.List) == 0 {
		fc.pop()
		return false
	}
	if merged != nil {
		state.setFrom(merged)
	}
	fc.pop()
	return merged != nil
}

func (fc *funcChecker) enqueue(queue *[]deferredCall, cvs []callableVal, inBubble, inPolling, conditional bool, args []argOrigin) {
	*queue = append(*queue, deferredCall{
		callables:   cloneCallables(cvs),
		inBubble:    inBubble,
		inPolling:   inPolling,
		stack:       slices.Clone(fc.stack),
		conditional: conditional,
		chain:       slices.Clone(fc.drainChain),
		args:        args,
	})
	if !fc.simulating {
		for _, cv := range cvs {
			if cv.lit != nil {
				fc.invokedLits[cv.lit] = true
			}
		}
	}
}

func (fc *funcChecker) enqueueOnCurrent(cvs []callableVal, inBubble, inPolling, conditional bool, args []argOrigin) {
	if len(fc.scopes) == 0 {
		return
	}
	if fc.simulating && len(fc.scopes) <= fc.simScopeFloor {
		fc.unrepeatable++ // an enclosing loop has a lower floor
		return
	}
	fc.enqueue(&fc.scopes[len(fc.scopes)-1].deferred, cvs, inBubble, inPolling, conditional, args)
}

func (fc *funcChecker) invokeAsyncCallables(cvs []callableVal, inBubble, inPolling bool, state *wallState, args []argOrigin) {
	if len(cvs) == 0 {
		return
	}
	fc.inCallbackCtx(inBubble, inPolling, func() {
		tmp := state.clone()
		fc.invokeCallableSet(cvs, fc.stack, tmp, false, false, args)
		state.mergeFrom(tmp)
	})
}

func (fc *funcChecker) walkDeferredOrGoCall(call *ast.CallExpr, state *wallState, isDefer bool) {
	if call == nil {
		return
	}
	fc.push(call)
	inBubble := fc.inBubbleContext(call)
	checkMemProbe(fc.pass, call, inBubble, fc.reportf)
	if !inBubble && !fc.inTestifyPollingCallback() {
		fc.checkTestifyDurationCompare(call, state)
	}
	isBubbleCall := astutil.IsPackageFunc(fc.pass, call, "testing/synctest", "Test", "Run")
	isPollingCall := astutil.IsTestifyFunc(fc.pass, call, astutil.TestifyPollingFuncs...)
	if _, isLit := ast.Unparen(call.Fun).(*ast.FuncLit); !isLit {
		fc.walkExpr(call.Fun, state, true)
	}
	called := fc.resolveCallables(call.Fun, state)
	var argOrigins []argOrigin
	if isBubbleCall || isPollingCall {
		for _, arg := range call.Args {
			if isFuncTypeExpr(fc.pass, arg) {
				if _, isLit := ast.Unparen(arg).(*ast.FuncLit); !isLit {
					fc.walkExpr(arg, state, true)
				}
				argCallables := fc.resolveCallables(arg, state)
				if isDefer {
					fc.enqueueOnCurrent(argCallables, fc.inBubbleContext(arg) || isBubbleCall, fc.pollingDepth > 0 || isPollingCall, fc.branchDepth > 0 || !isBubbleCall, nil)
				} else {
					fc.invokeAsyncCallables(argCallables, isBubbleCall, isPollingCall, state, nil)
				}
				continue
			}
			fc.walkExpr(arg, state, false)
		}
	} else {
		argOrigins = fc.walkAndCaptureArgs(call.Args, state, len(called) > 0 && !containsNilCallable(called))
	}
	if len(called) > 0 {
		if isDefer {
			fc.enqueueOnCurrent(called, inBubble, fc.pollingDepth > 0, fc.branchDepth > 0, argOrigins)
		} else {
			fc.invokeAsyncCallables(called, false, false, state, argOrigins)
		}
	}
	fc.pop()
}

func (fc *funcChecker) inBubbleContext(n ast.Node) bool {
	return fc.bubbleDepth > 0 || (n != nil && fc.inBubble(n))
}

func genericBase(pass *analysis.Pass, expr ast.Expr) ast.Expr {
	switch u := expr.(type) {
	case *ast.IndexListExpr:
		return u.X
	case *ast.IndexExpr:
		if tv, ok := pass.TypesInfo.Types[u.Index]; ok && tv.IsType() {
			return u.X
		}
	}
	return nil
}

func (fc *funcChecker) resolveCallables(e ast.Expr, state *wallState) []callableVal {
	if e == nil {
		return nil
	}
	switch x := ast.Unparen(e).(type) {
	case *ast.FuncLit:
		return []callableVal{{lit: x}}
	case *ast.Ident:
		if obj := fc.pass.TypesInfo.ObjectOf(x); obj != nil {
			if decl := fc.pctx.helpers[obj]; decl != nil {
				return []callableVal{{decl: decl}}
			}
			return state.callables[obj]
		}
	case *ast.SelectorExpr:
		if obj := fc.pass.TypesInfo.Uses[x.Sel]; obj != nil {
			if decl := fc.pctx.helpers[obj]; decl != nil {
				if sel := fc.pass.TypesInfo.Selections[x]; sel != nil && sel.Kind() == types.MethodExpr {
					return []callableVal{{decl: decl, isMethodExpr: true}}
				}
				var recvEnv *wallState
				if tv, ok := fc.pass.TypesInfo.Types[x.X]; !ok || !tv.IsType() {
					if recvObjs, _ := paramFieldObjs(fc.pass, decl.Recv); len(recvObjs) > 0 && recvObjs[0] != nil {
						orig := fc.captureArgOrigin(x.X, state)
						recvEnv = newWallState()
						fc.applyArgOrigins([]types.Object{recvObjs[0]}, []argOrigin{orig}, recvEnv)
						trimEnvDepth(recvEnv, maxClosureEnvDepth-1)
					}
				}
				return []callableVal{{decl: decl, env: recvEnv}}
			}
		}
	case *ast.IndexExpr:
		if isFuncOrFuncSliceExpr(fc.pass, x) {
			if base := genericBase(fc.pass, x); base != nil {
				return fc.resolveCallables(base, state)
			}
			if isFuncOrFuncSliceExpr(fc.pass, x.X) {
				return fc.resolveCallables(x.X, state)
			}
		}
	case *ast.IndexListExpr:
		if isFuncTypeExpr(fc.pass, x) {
			if base := genericBase(fc.pass, x); base != nil {
				return fc.resolveCallables(base, state)
			}
		}
	case *ast.SliceExpr:
		if isFuncOrFuncSliceExpr(fc.pass, x) && isFuncOrFuncSliceExpr(fc.pass, x.X) {
			return fc.resolveCallables(x.X, state)
		}
	case *ast.CompositeLit:
		if isFuncOrFuncSliceExpr(fc.pass, x) {
			var out []callableVal
			for _, elt := range x.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					elt = kv.Value
				}
				if cvs := fc.resolveCallables(elt, state); len(cvs) > 0 {
					mergeCallables(&out, cvs, false)
				}
			}
			return out
		}
	case *ast.CallExpr:
		if inner := funcConversionArg(fc.pass, x); inner != nil {
			return fc.resolveCallables(inner, state)
		}
		if slots := fc.getCallReturns(x); len(slots) > 0 && len(slots[0]) > 0 {
			return slots[0]
		}
	}
	return nil
}

func (fc *funcChecker) canCacheDecl(decl *ast.FuncDecl, cv callableVal, callArgs []argOrigin, state *wallState) bool {
	if !fc.reporting || fc.simulating || !cv.env.empty() || fc.inSubtestScope() || state.hasPkgVar() || fc.pctx.hasFuncOrSliceSig(decl) {
		return false
	}
	return !slices.ContainsFunc(callArgs, func(a argOrigin) bool { return a.flags != 0 || len(a.callables) > 0 })
}

func (fc *funcChecker) invokeCallableSet(cvs []callableVal, callStack []ast.Node, state *wallState, ownTestScope, isSubtest bool, callArgs []argOrigin) [][]callableVal {
	if len(cvs) == 0 {
		return nil
	}
	// Initialize merged directly from cvs[0] so nilaway proves merged is non-nil.
	merged := state.clone()
	retSlots := fc.invokeCallable(cvs[0], callStack, merged, ownTestScope, isSubtest, callArgs)
	for _, cv := range cvs[1:] {
		branch := state.clone()
		mergeReturnSlots(&retSlots, fc.invokeCallable(cv, callStack, branch, ownTestScope, isSubtest, callArgs))
		merged = mergeBranches(merged, branch)
	}
	state.setFrom(merged)
	return retSlots
}

func (fc *funcChecker) invokeCallable(cv callableVal, callStack []ast.Node, state *wallState, ownTestScope, isSubtest bool, callArgs []argOrigin) [][]callableVal {
	return fc.invokeCallableWithResume(cv, callStack, state, ownTestScope, isSubtest, callArgs, nil)
}

func (fc *funcChecker) invokeCallableWithResume(cv callableVal, callStack []ast.Node, state *wallState, ownTestScope, isSubtest bool, callArgs []argOrigin, parallelResume *wallState) [][]callableVal {
	var (
		key    ast.Node
		fnType *ast.FuncType
		body   *ast.BlockStmt
		recv   *ast.FieldList
	)
	switch {
	case cv.lit != nil && cv.lit.Type != nil && cv.lit.Body != nil:
		key, fnType, body = cv.lit, cv.lit.Type, cv.lit.Body
	case cv.decl != nil && cv.decl.Type != nil && cv.decl.Body != nil:
		key, fnType, body, recv = cv.decl, cv.decl.Type, cv.decl.Body, cv.decl.Recv
	default:
		return nil
	}
	if fc.activeCallables[key] {
		return nil
	}

	cacheable := cv.decl != nil && fc.canCacheDecl(cv.decl, cv, callArgs, state)
	var cKey declCacheKey
	var savedEnvSkip, savedTimedMeasure bool
	var rootCleanupsBefore, rootSubtestsBefore int
	if cacheable {
		cKey = declCacheKey{
			decl:      cv.decl,
			inBubble:  fc.bubbleDepth > 0 || cv.inBubble,
			inPolling: fc.pollingDepth > 0 || cv.inPolling,
		}
		if sig, ok := fc.pctx.declCache[cKey]; ok {
			fc.hasEnvSkip = fc.hasEnvSkip || sig.hasEnvSkip
			fc.hasTimedMeasure = fc.hasTimedMeasure || sig.hasTimedMeasure
			return nil
		}
		savedEnvSkip, savedTimedMeasure = fc.hasEnvSkip, fc.hasTimedMeasure
		fc.hasEnvSkip, fc.hasTimedMeasure = false, false
		if len(fc.scopes) > 0 {
			rootCleanupsBefore = len(fc.scopes[0].cleanups)
			rootSubtestsBefore = len(fc.scopes[0].parallelSubtests)
		}
	}

	fc.activeCallables[key] = true
	if cv.lit != nil && !fc.simulating {
		fc.invokedLits[cv.lit] = true
	}
	callerCond := fc.branchDepth > 0 || (len(fc.scopes) > 0 && fc.scopes[len(fc.scopes)-1].conditional)
	var subCallSnap *wallState
	if isSubtest && parallelResume == nil && !fc.simulating && !fc.inUncalled && !slices.Contains(fc.drainChain, key) {
		subCallSnap = state.clone()
	}

	savedStack, savedTargets, savedBranchDepth := fc.stack, fc.targets, fc.branchDepth
	savedCurDecl, savedFnBody, savedOrigins := fc.curDecl, fc.fnBody, fc.origins
	fc.stack = append(slices.Clone(callStack), key)
	fc.targets, fc.branchDepth = nil, 0
	if cv.decl != nil {
		fc.curDecl, fc.fnBody, fc.origins = cv.decl, cv.decl.Body, fc.pctx.declOrigins(cv.decl)
	}

	var testObj types.Object
	if ownTestScope {
		testObj = testingParamObj(fc.pass, fnType.Params)
	}
	scope := newInvScope(key, cv.decl, testObj, namedResultObjs(fc.pass, fnType.Results), isSubtest, callerCond)
	scope.closureEnv = cv.env
	scope.canPausePass1 = subCallSnap != nil
	scope.parallelResumeState = parallelResume
	fc.scopes = append(fc.scopes, scope)

	litState := state.clone()
	litState.overrideFrom(cv.env)
	if ownTestScope && testObj != nil {
		litState.own()
		delete(litState.testAliases, testObj)
	}
	if !ownTestScope && len(callArgs) > 0 {
		fc.bindCallParams(recv, cv.isMethodExpr, fnType.Params, callArgs, litState)
	}
	if fc.draining {
		fc.drainChain = append(fc.drainChain, key)
	}
	exitState := litState
	fc.inCallbackCtx(cv.inBubble, cv.inPolling, func() {
		fallsThrough := fc.walkBlock(body, litState)
		exitState = fc.finishScope(scope, litState, fallsThrough)
	})
	if isSubtest && scope.parallelSyncState != nil && subCallSnap != nil {
		if parent := fc.enclosingTestScope(); parent != nil {
			parent.parallelSubtests = append(parent.parallelSubtests, parallelSubtest{
				cv:          cv.clone(),
				stack:       slices.Clone(callStack),
				callState:   subCallSnap,
				inBubble:    fc.inBubbleContext(key),
				inPolling:   fc.pollingDepth > 0,
				conditional: callerCond,
			})
		}
	}
	if fc.draining {
		fc.drainChain = fc.drainChain[:len(fc.drainChain)-1]
	}

	isFrameOwned := func(obj types.Object) bool {
		return (obj != nil && obj.Pos() >= key.Pos() && obj.Pos() < key.End()) || cv.env.hasObj(obj)
	}
	ownedEnv := exitState.clone()
	ownedEnv.retain(isFrameOwned)
	if !ownedEnv.empty() {
		for i := range scope.returns {
			attachEnvToCallables(scope.returns[i], key.Pos(), key.End(), ownedEnv)
		}
		for obj, cvs := range exitState.callables {
			if !isFrameOwned(obj) {
				attachEnvToCallables(cvs, key.Pos(), key.End(), ownedEnv)
			}
		}
		for _, outer := range fc.scopes[:len(fc.scopes)-1] {
			if len(outer.cleanups)+len(outer.deferred) > 0 {
				fc.unrepeatable++ // attaching twice nests one level deeper
			}
			for i := range outer.cleanups {
				attachEnvToCallables(outer.cleanups[i].callables, key.Pos(), key.End(), ownedEnv)
			}
			for i := range outer.deferred {
				attachEnvToCallables(outer.deferred[i].callables, key.Pos(), key.End(), ownedEnv)
			}
		}
	}
	fc.scopes = fc.scopes[:len(fc.scopes)-1]

	fc.curDecl, fc.fnBody, fc.origins = savedCurDecl, savedFnBody, savedOrigins
	fc.branchDepth, fc.targets, fc.stack = savedBranchDepth, savedTargets, savedStack
	delete(fc.activeCallables, key)

	if cacheable {
		if !exitState.hasPkgVar() && (len(fc.scopes) == 0 || (len(fc.scopes[0].cleanups) == rootCleanupsBefore && len(fc.scopes[0].parallelSubtests) == rootSubtestsBefore)) {
			fc.pctx.declCache[cKey] = testSignals{hasEnvSkip: fc.hasEnvSkip, hasTimedMeasure: fc.hasTimedMeasure}
		}
		fc.hasEnvSkip = fc.hasEnvSkip || savedEnvSkip
		fc.hasTimedMeasure = fc.hasTimedMeasure || savedTimedMeasure
	}

	exitState.retain(func(obj types.Object) bool { return !isFrameOwned(obj) })
	state.retain(isFrameOwned)
	state.mergeFrom(exitState)
	return scope.returns
}

func mergeArgOrigin(a, b argOrigin) argOrigin {
	out := argOrigin{
		flags:     a.flags | b.flags,
		callables: cloneCallables(a.callables),
	}
	mergeCallables(&out.callables, b.callables, false)
	if a.testTarget == b.testTarget {
		out.testTarget = a.testTarget
	}
	return out
}

func (fc *funcChecker) bindCallParams(recv *ast.FieldList, isMethodExpr bool, params *ast.FieldList, args []argOrigin, calleeState *wallState) {
	objs, variadic := paramFieldObjs(fc.pass, params)
	if isMethodExpr && recv != nil {
		recvObjs, _ := paramFieldObjs(fc.pass, recv)
		objs = append(recvObjs, objs...)
	}
	bound := args
	if variadic && len(objs) > 0 {
		vIdx := len(objs) - 1
		if len(args) > vIdx+1 {
			bound = make([]argOrigin, vIdx+1)
			copy(bound, args[:vIdx])
			merged := args[vIdx]
			for _, extra := range args[vIdx+1:] {
				merged = mergeArgOrigin(merged, extra)
			}
			bound[vIdx] = merged
		}
	}
	fc.applyArgOrigins(objs, bound, calleeState)
}

func (fc *funcChecker) currentFuncLit() *ast.FuncLit {
	for _, n := range slices.Backward(fc.stack) {
		if lit, ok := n.(*ast.FuncLit); ok {
			return lit
		}
	}
	return nil
}

func (fc *funcChecker) resolveTestObj(expr ast.Expr, state *wallState) types.Object {
	obj := fc.identObj(expr)
	if obj == nil {
		return nil
	}
	if target, ok := state.testAliases[obj]; ok {
		return target
	}
	return obj
}

func (fc *funcChecker) isConditionalTo(targetIdx int) bool {
	return fc.branchDepth > 0 || fc.inUncalled ||
		slices.ContainsFunc(fc.scopes[targetIdx+1:], func(sc *invScope) bool { return sc.conditional })
}

func (fc *funcChecker) hasReturnFrom(targetIdx int) bool {
	return slices.ContainsFunc(fc.scopes[targetIdx:], func(sc *invScope) bool { return sc.hasReturn })
}

func (fc *funcChecker) findTestScope(recv ast.Expr, state *wallState, subtestOnly bool) (sc *invScope, idx int, resolved bool) {
	if recvObj := fc.resolveTestObj(recv, state); recvObj != nil {
		for i, sc := range slices.Backward(fc.scopes) {
			if sc.testObj == recvObj {
				if subtestOnly && !sc.isSubtest {
					return nil, -1, true
				}
				return sc, i, true
			}
		}
	}
	if subtestOnly {
		for i, sc := range slices.Backward(fc.scopes) {
			if sc.isSubtest {
				return sc, i, false
			}
		}
		return nil, -1, false
	}
	if len(fc.scopes) > 0 {
		return fc.scopes[0], 0, false
	}
	return nil, -1, false
}

func (fc *funcChecker) walkCallExpr(e *ast.CallExpr, state *wallState, captureReturn, discardReturn bool) {
	inBubble := fc.inBubbleContext(e)
	checkMemProbe(fc.pass, e, inBubble, fc.reportf)
	if !inBubble {
		if fc.reporting && (astutil.IsPackageFunc(fc.pass, e, "time", "Since") || fc.isWallSubCall(e, state)) && !fc.inPollingLoopExpr() {
			fc.hasTimedMeasure = true
		}
		if !fc.inTestifyPollingCallback() {
			fc.checkTestifyDurationCompare(e, state)
		}
	}
	isBubbleCall := astutil.IsPackageFunc(fc.pass, e, "testing/synctest", "Test", "Run")
	isSubtestCall := isTestingMethod(fc.pass, e, "Run")
	isCleanupCall := isTestingMethod(fc.pass, e, "Cleanup")
	isPollingCall := astutil.IsTestifyFunc(fc.pass, e, astutil.TestifyPollingFuncs...)

	if !fc.inUncalled && isTestingMethod(fc.pass, e, "Parallel") {
		fc.unrepeatable++
		if recv, _ := testingCallReceiver(fc.pass, e); recv != nil {
			if sc, scIdx, _ := fc.findTestScope(recv, state, true); sc != nil {
				sc.parallelSyncState = joinState(sc.parallelSyncState, state)
				if !fc.isConditionalTo(scIdx) && !fc.hasReturnFrom(scIdx) {
					sc.parallelUncond = true
					if sc.canPausePass1 {
						sc.pausedPass1 = true
					}
				}
				if sc.parallelResumeState != nil {
					isLocal := func(obj types.Object) bool {
						return (sc.fnNode != nil && obj != nil && obj.Pos() >= sc.fnNode.Pos() && obj.Pos() < sc.fnNode.End()) || sc.closureEnv.hasObj(obj)
					}
					resumed := sc.parallelResumeState.clone()
					resumed.retain(func(obj types.Object) bool { return !isLocal(obj) })
					state.retain(isLocal)
					state.mergeFrom(resumed)
				}
			}
		}
		if fc.isPausedPass1() {
			return
		}
	}

	var retSlots [][]callableVal
	if funLit, ok := ast.Unparen(e.Fun).(*ast.FuncLit); ok {
		argOrigins := fc.walkAndCaptureArgs(e.Args, state, true)
		retSlots = fc.invokeCallable(callableVal{lit: funLit}, fc.stack, state, false, false, argOrigins)
	} else {
		fc.walkExpr(e.Fun, state, true)
		called := fc.resolveCallables(e.Fun, state)
		var cleanupRecv ast.Expr
		var cleanupArgIdx int
		if isCleanupCall {
			cleanupRecv, cleanupArgIdx = testingCallReceiver(fc.pass, e)
		}
		var argOrigins []argOrigin
		if len(called) > 0 {
			argOrigins = make([]argOrigin, len(e.Args))
		}
		deferFuncArgs := len(called) > 0 && !containsNilCallable(called)
		for argIdx, arg := range e.Args {
			if isBubbleCall || isSubtestCall || (isCleanupCall && argIdx == cleanupArgIdx) || isPollingCall {
				if isFuncTypeExpr(fc.pass, arg) {
					fc.walkExpr(arg, state, true)
				}
				if argCallables := fc.resolveCallables(arg, state); len(argCallables) > 0 {
					switch {
					case isPollingCall:
						fc.invokeAsyncCallables(argCallables, false, true, state, nil)
					case isCleanupCall:
						if cleanupRecv != nil {
							if targetScope, targetIdx, resolved := fc.findTestScope(cleanupRecv, state, false); targetScope != nil {
								if !fc.simulating || targetIdx >= fc.simScopeFloor {
									fc.enqueue(&targetScope.cleanups, argCallables, fc.inBubbleContext(arg), fc.pollingDepth > 0, fc.isConditionalTo(targetIdx) || !resolved, nil)
								} else {
									fc.unrepeatable++ // an enclosing loop has a lower floor
								}
								continue
							}
						}
						fc.walkExpr(arg, state, false)
					default:
						fc.inCallbackCtx(isBubbleCall, false, func() {
							fc.invokeCallableSet(argCallables, fc.stack, state, isSubtestCall || isBubbleCall, isSubtestCall, nil)
						})
					}
					continue
				}
				if isFuncTypeExpr(fc.pass, arg) {
					continue
				}
			}
			if deferFuncArgs && isFuncOrFuncSliceExpr(fc.pass, arg) {
				fc.walkExpr(arg, state, true)
			} else {
				fc.walkExpr(arg, state, false)
				if len(called) == 0 && isFuncTypeExpr(fc.pass, arg) {
					if argCallables := fc.resolveCallables(arg, state); len(argCallables) > 0 {
						if fc.inBubbleContext(arg) || fc.pollingDepth > 0 {
							fc.invokeAsyncCallables(argCallables, false, false, state, nil)
						} else {
							saved := make(map[*ast.FuncLit]bool, len(argCallables))
							for _, cv := range argCallables {
								if cv.lit != nil {
									saved[cv.lit] = fc.invokedLits[cv.lit]
								}
							}
							fc.invokeAsyncCallables(argCallables, false, false, state, nil)
							for lit, was := range saved {
								if !was {
									delete(fc.invokedLits, lit)
								}
							}
						}
					}
				}
			}
			if argOrigins != nil {
				argOrigins[argIdx] = fc.captureArgOrigin(arg, state)
			}
		}
		if len(called) > 0 {
			retSlots = fc.invokeCallableSet(called, fc.stack, state, false, false, argOrigins)
		}
	}

	if captureReturn {
		fc.setCallReturns(e, retSlots)
	} else if discardReturn {
		for _, slot := range retSlots {
			fc.markReturnedCallables(slot, false)
		}
	} else {
		for _, slot := range retSlots {
			fc.invokeAsyncCallables(slot, false, false, state, nil)
		}
	}
}

func isNilIdent(pass *analysis.Pass, expr ast.Expr) bool {
	id, ok := ast.Unparen(expr).(*ast.Ident)
	if !ok {
		return false
	}
	_, isNil := pass.TypesInfo.Uses[id].(*types.Nil)
	return isNil
}

func (fc *funcChecker) invokeHelperDecls(cvs []callableVal, state *wallState) {
	var decls []callableVal
	for _, cv := range cvs {
		if cv.decl != nil {
			decls = append(decls, cv)
		}
	}
	fc.invokeAsyncCallables(decls, false, false, state, nil)
}

func (fc *funcChecker) walkExpr(expr ast.Expr, state *wallState, deferValue bool) {
	if expr == nil {
		return
	}
	parent := parentNode(fc.stack)
	fc.push(expr)

	switch e := expr.(type) {
	case *ast.CallExpr:
		if deferValue {
			if inner := funcConversionArg(fc.pass, e); inner != nil {
				fc.walkExpr(inner, state, true)
				break
			}
			fc.walkCallExpr(e, state, true, false)
		} else {
			fc.walkCallExpr(e, state, false, false)
		}

	case *ast.Ident:
		if !deferValue || !isFuncOrFuncSliceExpr(fc.pass, e) {
			fc.invokeHelperDecls(fc.resolveCallables(e, state), state)
		}

	case *ast.BinaryExpr:
		if !fc.inBubbleContext(e) && isOrderOp(e.Op) && (fc.isWallDur(e.X, state) || fc.isWallDur(e.Y, state)) && !fc.inPollingLoopExpr() {
			fc.reportf(e.Pos(), "wall-clock duration comparison in Test function makes the test timing-dependent; move timing measurements to func Benchmark* or run under testing/synctest")
		}
		if (e.Op == token.EQL || e.Op == token.NEQ) && (isNilIdent(fc.pass, e.X) || isNilIdent(fc.pass, e.Y)) {
			fc.walkExpr(e.X, state, true)
			fc.walkExpr(e.Y, state, true)
			break
		}
		fc.walkExpr(e.X, state, false)
		if e.Op == token.LAND || e.Op == token.LOR {
			rhsState := state.clone()
			fc.withBranch(true, func() { fc.walkExpr(e.Y, rhsState, false) })
			state.setFrom(mergeBranches(state, rhsState))
		} else {
			fc.walkExpr(e.Y, state, false)
		}

	case *ast.FuncLit:
		if !fc.simulating && !fc.uncalledQueued[e] && len(fc.scopes) > 0 {
			fc.uncalledQueued[e] = true
			sc := fc.scopes[len(fc.scopes)-1]
			sc.uncalledClosures = append(sc.uncalledClosures, uncalledClosure{
				lit:      e,
				defState: state.clone(),
				stack:    slices.Clone(fc.stack[:len(fc.stack)-1]),
			})
		}

	case *ast.ParenExpr:
		fc.walkExpr(e.X, state, deferValue)
	case *ast.UnaryExpr:
		fc.walkExpr(e.X, state, false)
	case *ast.StarExpr:
		fc.walkExpr(e.X, state, false)
	case *ast.TypeAssertExpr:
		fc.walkExpr(e.X, state, false)
	case *ast.Ellipsis:
		fc.walkExpr(e.Elt, state, false)

	case *ast.SelectorExpr:
		if obj := fc.pass.TypesInfo.Uses[e.Sel]; obj != nil && fc.pctx.helpers[obj] != nil {
			if tv, ok := fc.pass.TypesInfo.Types[e.X]; !ok || !tv.IsType() {
				fc.walkExpr(e.X, state, true)
				fc.markCallReturns(e.X, false)
			}
			if !deferValue {
				fc.invokeHelperDecls(fc.resolveCallables(e, state), state)
			}
			break
		}
		fc.walkExpr(e.X, state, false)

	case *ast.IndexExpr:
		if deferValue && isFuncOrFuncSliceExpr(fc.pass, e) {
			if base := genericBase(fc.pass, e); base != nil {
				fc.walkExpr(base, state, true)
				break
			}
			if isFuncOrFuncSliceExpr(fc.pass, e.X) {
				fc.walkExpr(e.X, state, true)
				fc.walkExpr(e.Index, state, false)
				break
			}
		}
		fc.walkExpr(e.X, state, false)
		fc.walkExpr(e.Index, state, false)

	case *ast.IndexListExpr:
		if deferValue && isFuncTypeExpr(fc.pass, e) {
			if base := genericBase(fc.pass, e); base != nil {
				fc.walkExpr(base, state, true)
				break
			}
		}
		fc.walkExpr(e.X, state, false)
		for _, idx := range e.Indices {
			fc.walkExpr(idx, state, false)
		}

	case *ast.SliceExpr:
		fc.walkExpr(e.X, state, deferValue && isFuncOrFuncSliceExpr(fc.pass, e) && isFuncOrFuncSliceExpr(fc.pass, e.X))
		fc.walkExpr(e.Low, state, false)
		fc.walkExpr(e.High, state, false)
		fc.walkExpr(e.Max, state, false)

	case *ast.CompositeLit:
		deferElts := deferValue && isFuncOrFuncSliceExpr(fc.pass, e)
		for _, elt := range e.Elts {
			if kv, ok := elt.(*ast.KeyValueExpr); ok && deferElts {
				fc.walkExpr(kv.Key, state, false)
				fc.walkExpr(kv.Value, state, true)
			} else {
				fc.walkExpr(elt, state, deferElts)
			}
		}

	case *ast.KeyValueExpr:
		fc.walkExpr(e.Key, state, false)
		fc.walkExpr(e.Value, state, false)
	}

	if fc.reporting {
		checkSQLGenerator(fc.pass, fc.fnBody, expr, parent, fc.reportedSQLConsts, fc.reportf)
	}
	fc.pop()
}

func isConstTrue(pass *analysis.Pass, expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	tv, ok := pass.TypesInfo.Types[expr]
	return ok && tv.Value != nil && tv.Value.Kind() == constant.Bool && constant.BoolVal(tv.Value)
}

func rangeLoopCardinality(expr ast.Expr, origins *funcOrigins, curFunc *ast.FuncLit) (nonEmpty, singleIter bool) {
	if bound, ok := origins.resolveInt64(expr, curFunc); ok && bound > 0 {
		return true, bound == 1
	}
	if cl, ok := ast.Unparen(expr).(*ast.CompositeLit); ok {
		if tv, ok := origins.pass.TypesInfo.Types[cl]; ok && tv.Type != nil {
			switch typ := tv.Type.Underlying().(type) {
			case *types.Array:
				return typ.Len() > 0, typ.Len() == 1
			case *types.Slice:
				if len(cl.Elts) == 0 {
					return false, false
				}
				if slices.ContainsFunc(cl.Elts, func(elt ast.Expr) bool { _, k := elt.(*ast.KeyValueExpr); return k }) {
					return true, false
				}
				return true, len(cl.Elts) == 1
			case *types.Map:
				return len(cl.Elts) > 0, len(cl.Elts) == 1
			}
		}
		return len(cl.Elts) > 0, false
	}
	if s, ok := constantString(origins.pass, expr); ok {
		n := utf8.RuneCountInString(s)
		return n > 0, n == 1
	}
	return false, false
}

func (fc *funcChecker) handleUnassignedSlot(cvs []callableVal, discard, markIfDiscard bool, state *wallState) {
	if len(cvs) == 0 {
		return
	}
	if discard {
		if markIfDiscard {
			fc.markReturnedCallables(cvs, false)
		}
		return
	}
	fc.invokeAsyncCallables(cvs, false, false, state, nil)
}

func (fc *funcChecker) applyValueSpec(vs *ast.ValueSpec, state *wallState) {
	if len(vs.Values) == 0 {
		for _, id := range vs.Names {
			fc.clearIdent(id, state)
		}
		return
	}
	objs := make([]types.Object, len(vs.Names))
	discard := make([]bool, len(vs.Names))
	for i, id := range vs.Names {
		if id.Name == "_" {
			discard[i] = true
		} else {
			objs[i] = fc.pass.TypesInfo.Defs[id]
		}
	}
	fc.applyTargets(objs, discard, vs.Values, state)
}

func (fc *funcChecker) applyAssign(s *ast.AssignStmt, state *wallState) {
	if s.Tok != token.ASSIGN && s.Tok != token.DEFINE {
		if len(s.Lhs) == 1 && len(s.Rhs) == 1 {
			if obj := fc.identObj(s.Lhs[0]); obj != nil {
				flags := fc.exprFlags(s.Rhs[0], state) &^ flagWallTime
				if flags != 0 {
					state.setOrigin(obj, state.origins[obj]|flags)
				}
				fc.markPostWritten(obj)
			}
		}
		return
	}
	objs := make([]types.Object, len(s.Lhs))
	discard := make([]bool, len(s.Lhs))
	for i, lhs := range s.Lhs {
		objs[i] = fc.identObj(lhs)
		id, ok := ast.Unparen(lhs).(*ast.Ident)
		discard[i] = ok && id.Name == "_"
	}
	fc.applyTargets(objs, discard, s.Rhs, state)
}

func (fc *funcChecker) applyTargets(objs []types.Object, discard []bool, rhs []ast.Expr, state *wallState) {
	if len(rhs) == 1 && len(objs) > 1 {
		flags := fc.exprFlags(rhs[0], state)
		var retSlots [][]callableVal
		if call, ok := ast.Unparen(rhs[0]).(*ast.CallExpr); ok {
			retSlots = fc.getCallReturns(call)
		}
		for i, obj := range objs {
			var slot []callableVal
			if i < len(retSlots) {
				slot = retSlots[i]
			}
			if obj == nil {
				fc.handleUnassignedSlot(slot, i < len(discard) && discard[i], true, state)
				continue
			}
			state.assignCallables(obj, slot)
			if len(slot) > 0 {
				fc.markReturnedCallables(slot, true)
			}
			if isTestingType(obj.Type(), "T", "TB") {
				state.setTestAlias(obj, nil)
			}
			setWallOrigin(state, obj, flags)
			fc.markPostWritten(obj)
		}
		return
	}
	if len(objs) != len(rhs) {
		return
	}
	origins := make([]argOrigin, len(rhs))
	for i, e := range rhs {
		origins[i] = fc.captureArgOrigin(e, state)
	}
	fc.applyArgOrigins(objs, origins, state)
	for i, obj := range objs {
		_, rhsIsCall := ast.Unparen(rhs[i]).(*ast.CallExpr)
		if obj == nil {
			fc.handleUnassignedSlot(origins[i].callables, i < len(discard) && discard[i], rhsIsCall, state)
			continue
		}
		if rhsIsCall {
			fc.markReturnedCallables(origins[i].callables, true)
		}
		fc.markPostWritten(obj)
	}
}

func (fc *funcChecker) markPostWritten(obj types.Object) {
	if obj == nil || fc.inUncalled {
		return
	}
	for _, sc := range slices.Backward(fc.scopes) {
		if sc.parallelSyncState != nil {
			if sc.postWritten == nil {
				sc.postWritten = map[types.Object]bool{}
			}
			sc.postWritten[obj] = true
		}
	}
}

func (fc *funcChecker) exprFlags(expr ast.Expr, state *wallState) originFlags {
	var flags originFlags
	if fc.isWallTime(expr, state) {
		flags |= flagWallTime
	} else if fc.isWallDur(expr, state) {
		flags |= flagWallDur
	}
	if ev, sev := fc.exprEnvKind(expr, state); ev || sev {
		if ev {
			flags |= flagEnv
		}
		if sev {
			flags |= flagScaleEnv
		}
	}
	return flags
}

func (fc *funcChecker) captureArgOrigin(arg ast.Expr, state *wallState) argOrigin {
	return argOrigin{
		flags:      fc.exprFlags(arg, state),
		callables:  cloneCallables(fc.resolveCallables(arg, state)),
		testTarget: fc.resolveTestObj(arg, state),
	}
}

func (fc *funcChecker) walkAndCaptureArgs(args []ast.Expr, state *wallState, deferFuncArgs bool) []argOrigin {
	origins := make([]argOrigin, len(args))
	for i, arg := range args {
		fc.walkExpr(arg, state, deferFuncArgs && isFuncOrFuncSliceExpr(fc.pass, arg))
		origins[i] = fc.captureArgOrigin(arg, state)
	}
	return origins
}

func (fc *funcChecker) applyArgOrigins(objs []types.Object, origins []argOrigin, state *wallState) {
	for i, obj := range objs {
		if obj == nil || i >= len(origins) {
			continue
		}
		orig := origins[i]
		state.assignCallables(obj, orig.callables)
		if isTestingType(obj.Type(), "T", "TB") {
			state.setTestAlias(obj, orig.testTarget)
		}
		setWallOrigin(state, obj, orig.flags)
	}
}

func setWallOrigin(state *wallState, obj types.Object, flags originFlags) {
	if flags == 0 {
		state.clearOrigin(obj)
	} else {
		state.setOrigin(obj, flags)
	}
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
		state.clearOrigin(obj)
		state.assignCallables(obj, nil)
		if isTestingType(obj.Type(), "T", "TB") {
			state.setTestAlias(obj, nil)
		}
		fc.markPostWritten(obj)
	}
}

type intWrite struct {
	node        ast.Node
	ownerFunc   *ast.FuncLit
	isConstInit bool
	isDecl      bool
	val         int64
	inControl   bool
}

// funcOrigins tracks intraprocedural integer write history inside a single func Test*:
//   - writes / zeroInit / declFunc / addrTaken / gotoFuncs: per-variable write
//     history scoped to the enclosing FuncLit (nil for the top-level Test*)
type funcOrigins struct {
	pass      *analysis.Pass
	anyFunc   bool // resolve values regardless of the reading function
	writes    map[types.Object][]intWrite
	zeroInit  map[types.Object]bool
	declFunc  map[types.Object]*ast.FuncLit
	addrTaken map[types.Object]bool
	gotoFuncs map[*ast.FuncLit]bool
}

func collectFuncOrigins(pass *analysis.Pass, body *ast.BlockStmt) *funcOrigins {
	o := &funcOrigins{
		pass:      pass,
		writes:    map[types.Object][]intWrite{},
		zeroInit:  map[types.Object]bool{},
		declFunc:  map[types.Object]*ast.FuncLit{},
		addrTaken: map[types.Object]bool{},
		gotoFuncs: map[*ast.FuncLit]bool{},
	}

	type frame struct {
		isCtrl, isFunc bool
		savedCtrlDep   int
	}
	var frames []frame
	var funcStack []*ast.FuncLit
	controlDepth := 0
	curOwner := func() *ast.FuncLit {
		if len(funcStack) == 0 {
			return nil
		}
		return funcStack[len(funcStack)-1]
	}
	recordWrite := func(expr ast.Expr, node ast.Node, rhs ast.Expr, isDecl bool) {
		if expr == nil {
			return
		}
		id, ok := ast.Unparen(expr).(*ast.Ident)
		if !ok || id.Name == "_" {
			return
		}
		obj := pass.TypesInfo.ObjectOf(id)
		if obj == nil {
			return
		}
		v, isConst := constantInt64(pass, rhs)
		if isDecl {
			o.declFunc[obj] = curOwner()
		}
		o.writes[obj] = append(o.writes[obj], intWrite{
			node:        node,
			ownerFunc:   curOwner(),
			isConstInit: isConst,
			isDecl:      isDecl,
			val:         v,
			inControl:   controlDepth > 0,
		})
	}

	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil {
			if len(frames) > 0 {
				f := frames[len(frames)-1]
				frames = frames[:len(frames)-1]
				if f.isFunc {
					funcStack = funcStack[:len(funcStack)-1]
					controlDepth = f.savedCtrlDep
				} else if f.isCtrl {
					controlDepth--
				}
			}
			return false
		}
		var fr frame
		switch cur := n.(type) {
		case *ast.FuncLit:
			fr = frame{isFunc: true, savedCtrlDep: controlDepth}
			funcStack = append(funcStack, cur)
			controlDepth = 0
		case *ast.IfStmt, *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			fr = frame{isCtrl: true}
			controlDepth++
		}
		frames = append(frames, fr)

		switch node := n.(type) {
		case *ast.BranchStmt:
			if node.Tok == token.GOTO {
				o.gotoFuncs[curOwner()] = true
			}
		case *ast.RangeStmt:
			recordWrite(node.Key, node, nil, false)
			recordWrite(node.Value, node, nil, false)
		case *ast.AssignStmt:
			if (node.Tok == token.ASSIGN || node.Tok == token.DEFINE) && len(node.Lhs) == len(node.Rhs) {
				for i, lhs := range node.Lhs {
					id, _ := ast.Unparen(lhs).(*ast.Ident)
					isDecl := node.Tok == token.DEFINE && id != nil && pass.TypesInfo.Defs[id] != nil
					recordWrite(lhs, node, node.Rhs[i], isDecl)
				}
				return true
			}
			for _, lhs := range node.Lhs {
				recordWrite(lhs, node, nil, false)
			}
		case *ast.ValueSpec:
			if len(node.Values) == 0 {
				for _, id := range node.Names {
					if obj := pass.TypesInfo.Defs[id]; id.Name != "_" && obj != nil && isIntType(obj.Type()) {
						o.zeroInit[obj] = true
						o.declFunc[obj] = curOwner()
					}
				}
			} else if len(node.Names) == len(node.Values) {
				for i, id := range node.Names {
					if pass.TypesInfo.Defs[id] != nil {
						recordWrite(id, node, node.Values[i], true)
					}
				}
			}
		case *ast.IncDecStmt:
			recordWrite(node.X, node, nil, false)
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

	return o
}

// constBefore reports whether w establishes a guaranteed constant value for
// obj at pos inside curFunc.
func (o *funcOrigins) constBefore(obj types.Object, w intWrite, pos token.Pos, curFunc *ast.FuncLit) bool {
	if !w.isConstInit {
		return false
	}
	if w.isDecl {
		return true
	}
	return !w.inControl &&
		!o.gotoFuncs[w.ownerFunc] &&
		w.ownerFunc == o.declFunc[obj] &&
		(o.anyFunc || w.ownerFunc == curFunc || w.ownerFunc == nil) &&
		w.node.Pos() < pos
}

// omittedInitStart returns the proven loop-entry value for loopObj in a
// ForStmt without an Init statement. It succeeds only when loopObj's address
// is never taken and its only mutation besides loopStmt.Post is either its
// zero-valued var declaration or a single unconditional constant assignment
// before loopStmt.
func (o *funcOrigins) omittedInitStart(loopObj types.Object, loopStmt *ast.ForStmt, curFunc *ast.FuncLit) (int64, bool) {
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
	if len(otherWrites) == 1 && o.constBefore(loopObj, otherWrites[0], loopStmt.Pos(), curFunc) {
		return otherWrites[0].val, true
	}
	return 0, false
}

func (o *funcOrigins) resolveInt64(expr ast.Expr, curFunc *ast.FuncLit) (int64, bool) {
	if v, ok := constantInt64(o.pass, expr); ok {
		return v, true
	}
	if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
		if obj := o.pass.TypesInfo.ObjectOf(id); obj != nil && !o.addrTaken[obj] {
			ws := o.writes[obj]
			if len(ws) == 1 && o.constBefore(obj, ws[0], expr.Pos(), curFunc) {
				return ws[0].val, true
			}
		}
	}
	return 0, false
}

func (fc *funcChecker) exprEnvKind(expr ast.Expr, state *wallState) (usesEnv, usesScale bool) {
	if expr == nil {
		return false, false
	}
	ast.Inspect(expr, func(n ast.Node) bool {
		if usesEnv && usesScale {
			return false
		}
		switch node := n.(type) {
		case *ast.CallExpr:
			if astutil.IsPackageFunc(fc.pass, node, "os", "Getenv", "LookupEnv") {
				name, ok := constantString(fc.pass, astutil.ArgAt(node, 0))
				if ok && isScaleEnvVarName(name) {
					usesEnv, usesScale = true, true
				} else if !ok || !isServiceConfigEnvVarName(name) {
					usesEnv = true
				}
				return false
			}
		case *ast.Ident:
			if obj := fc.pass.TypesInfo.ObjectOf(node); obj != nil {
				usesEnv = usesEnv || (state.origins[obj]&flagEnv != 0)
				usesScale = usesScale || (state.origins[obj]&flagScaleEnv != 0)
			}
		}
		return true
	})
	return usesEnv, usesScale
}

func (fc *funcChecker) exprUsesEnv(expr ast.Expr, state *wallState) bool {
	u, _ := fc.exprEnvKind(expr, state)
	return u
}

func (fc *funcChecker) exprUsesScaleEnv(expr ast.Expr, state *wallState) bool {
	_, s := fc.exprEnvKind(expr, state)
	return s
}

func (fc *funcChecker) isEnvGatedSkip(stmt *ast.IfStmt, state *wallState) bool {
	if !fc.exprUsesEnv(stmt.Cond, state) {
		return false
	}
	elseBlk, _ := stmt.Else.(*ast.BlockStmt)
	return blockHasSkip(fc.pass, stmt.Body) || blockHasSkip(fc.pass, elseBlk)
}

func constantString(pass *analysis.Pass, expr ast.Expr) (string, bool) {
	if expr == nil {
		return "", false
	}
	if tv, ok := pass.TypesInfo.Types[expr]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		return constant.StringVal(tv.Value), true
	}
	return "", false
}

var (
	scaleEnvWords = map[string]bool{
		"volume": true, "gigabyte": true, "scale": true, "scales": true, "scaling": true,
		"stress": true, "stresses": true, "stressing": true, "perf": true, "performance": true,
		"soak": true, "soaks": true, "soaking": true, "drill": true, "drills": true,
		"heavy": true, "million": true,
	}
	serviceConfigEnvWords = map[string]bool{
		"dsn": true, "url": true, "uri": true, "addr": true, "address": true, "host": true,
		"port": true, "endpoint": true, "socket": true, "sock": true, "token": true,
		"secret": true, "password": true, "credentials": true,
	}
	rowCountWords = map[string]bool{
		"row": true, "rows": true, "item": true, "items": true, "record": true, "records": true,
		"entry": true, "entries": true, "msg": true, "msgs": true, "message": true, "messages": true,
		"doc": true, "docs": true, "document": true, "documents": true, "node": true, "nodes": true,
		"issue": true, "issues": true, "user": true, "users": true, "event": true, "events": true,
		"seed": true, "seeds": true, "count": true, "num": true, "total": true, "batch": true, "batches": true,
	}
	explicitByteWords = map[string]bool{
		"byte": true, "bytes": true, "buf": true, "buffer": true,
		"kb": true, "mb": true, "gb": true, "kib": true, "mib": true, "gib": true,
		"char": true, "chars": true, "rune": true, "runes": true, "bit": true, "bits": true,
		"pixel": true, "pixels": true, "octet": true, "octets": true,
	}
	scaleDrillWords = map[string]bool{
		"bench": true, "benches": true, "benchmark": true, "benchmarks": true,
		"scale": true, "scales": true, "scaling": true, "stress": true, "stresses": true, "stressing": true,
		"perf": true, "performance": true, "soak": true, "soaks": true, "soaking": true,
		"drill": true, "drills": true, "volume": true, "gigabyte": true,
	}
)

func hasAnyWord(name string, words map[string]bool) bool {
	return slices.ContainsFunc(splitWords(name), func(w string) bool { return words[w] })
}

func exprHasIdentWord(expr ast.Expr, words map[string]bool) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		if id, ok := n.(*ast.Ident); ok && hasAnyWord(id.Name, words) {
			found = true
			return false
		}
		return true
	})
	return found
}

func isScaleEnvVarName(name string) bool {
	return hasAnyWord(strings.TrimPrefix(strings.ToUpper(name), "KENN_BENCH_"), scaleEnvWords)
}

func isServiceConfigEnvVarName(name string) bool {
	return hasAnyWord(name, serviceConfigEnvWords)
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
		if call, ok := n.(*ast.CallExpr); ok && isTestingMethod(pass, call, "Skip", "Skipf", "SkipNow") {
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
		return state.origins[fc.pass.TypesInfo.ObjectOf(e)]&flagWallTime != 0
	case *ast.CallExpr:
		if astutil.IsPackageFunc(fc.pass, e, "time", "Now") {
			return !fc.inBubbleContext(e)
		}
		if isNamedTypeMethod(fc.pass, e, "time", "Time", "UTC", "Local", "In") {
			recv, _ := testingCallReceiver(fc.pass, e)
			return fc.isWallTime(recv, state)
		}
	}
	return false
}

func (fc *funcChecker) isWallSubCall(call *ast.CallExpr, state *wallState) bool {
	if !isNamedTypeMethod(fc.pass, call, "time", "Time", "Sub") {
		return false
	}
	recv, argOff := testingCallReceiver(fc.pass, call)
	return fc.isWallTime(recv, state) || fc.isWallTime(astutil.ArgAt(call, argOff), state)
}

func (fc *funcChecker) isWallDur(expr ast.Expr, state *wallState) bool {
	if expr == nil {
		return false
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return state.origins[fc.pass.TypesInfo.ObjectOf(e)]&flagWallDur != 0
	case *ast.UnaryExpr:
		return (e.Op == token.ADD || e.Op == token.SUB) && fc.isWallDur(e.X, state)
	case *ast.BinaryExpr:
		switch e.Op {
		case token.ADD, token.SUB, token.MUL, token.QUO, token.REM:
			return fc.isWallDur(e.X, state) || fc.isWallDur(e.Y, state)
		default:
		}
	case *ast.CallExpr:
		if astutil.IsPackageFunc(fc.pass, e, "time", "Since") {
			return !fc.inBubbleContext(e) || fc.isWallTime(astutil.ArgAt(e, 0), state)
		}
		if fc.isWallSubCall(e, state) {
			return true
		}
		if isNamedTypeMethod(fc.pass, e, "time", "Duration", "Abs", "Round", "Truncate", "Seconds", "Milliseconds", "Microseconds", "Nanoseconds", "Minutes", "Hours") {
			recv, _ := testingCallReceiver(fc.pass, e)
			return fc.isWallDur(recv, state)
		}
		if tv, ok := fc.pass.TypesInfo.Types[e.Fun]; ok && tv.IsType() && len(e.Args) == 1 {
			return fc.isWallDur(e.Args[0], state)
		}
	}
	return false
}

func (fc *funcChecker) inPollingLoopExpr() bool {
	if fc.inTestifyPollingCallback() {
		return true
	}
	for i := len(fc.stack) - 2; i >= 0; i-- {
		switch p := fc.stack[i].(type) {
		case *ast.ForStmt:
			return i+1 < len(fc.stack) && p.Cond == fc.stack[i+1] && postUpdatedObj(fc.pass, p.Post) == nil
		case *ast.IfStmt:
			return i+1 < len(fc.stack) && p.Cond == fc.stack[i+1] && bodyExitsLoop(fc.pass, p.Body) && hasEnclosingPollLoop(fc.pass, fc.stack[:i])
		case *ast.BlockStmt, *ast.FuncLit:
			return false
		}
	}
	return false
}

func (fc *funcChecker) inTestifyPollingCallback() bool {
	return fc.pollingDepth > 0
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

func checkMemProbe(pass *analysis.Pass, call *ast.CallExpr, inBubble bool, reportf func(token.Pos, string, ...any)) {
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	if fn == nil || !isMemProbe(fn) {
		return
	}
	switch {
	case astutil.IsFunc(fn, "testing", "AllocsPerRun"),
		astutil.IsFunc(fn, "runtime", "ReadMemStats"),
		astutil.IsFunc(fn, "runtime/debug", "ReadGCStats"):
		reportf(call.Pos(), "%s probes process-global allocations or memory in a Test function; move memory/allocation checks to func Benchmark* with b.ReportAllocs() and -benchmem", astutil.CalleeName(pass, call))
	case astutil.IsFunc(fn, "runtime/debug", "SetMemoryLimit"):
		if v, ok := constantInt64(pass, astutil.ArgAt(call, 0)); ok && v < 0 {
			return
		}
		reportf(call.Pos(), "debug.SetMemoryLimit changes the process-wide memory limit in a Test function; move it to func Benchmark*")
	case astutil.IsFunc(fn, "go.kenn.io/kit/growthtest", "Allocs"):
		reportf(call.Pos(), "growthtest.Allocs probes process-global allocations in a Test function; move allocation checks to func Benchmark* with b.ReportAllocs() and -benchmem")
	case astutil.IsFunc(fn, "go.kenn.io/kit/growthtest", "Fastest"):
		if !inBubble {
			reportf(call.Pos(), "growthtest.Fastest measures wall-clock duration in a Test function; move timing measurements to func Benchmark* or use a deterministic counter")
		}
	case isNamedTypeMethod(pass, call, "os", "File", "Truncate"):
		if size, ok := constantInt64(pass, astutil.ArgAt(call, 0)); ok && size >= largeTruncateBytes {
			reportf(call.Pos(), "os.File.Truncate(%d) creates a multi-megabyte fixture in a Test function; use a smaller fixture in Test* or move to func Benchmark*", size)
		}
	}
}

// isMemProbe reports whether checkMemProbe can report a call to fn.
func isMemProbe(fn *types.Func) bool {
	return astutil.IsFunc(fn, "testing", "AllocsPerRun") ||
		astutil.IsFunc(fn, "runtime", "ReadMemStats") ||
		astutil.IsFunc(fn, "runtime/debug", "ReadGCStats", "SetMemoryLimit") ||
		astutil.IsFunc(fn, "go.kenn.io/kit/growthtest", "Allocs", "Fastest") ||
		astutil.IsFunc(fn, "os", "Truncate")
}

// bodyAlwaysExitsFirstIter reports whether body unconditionally exits its
// enclosing loop on the first iteration without executing a continue targeting
// that loop.
func bodyAlwaysExitsFirstIter(pass *analysis.Pass, body *ast.BlockStmt, loopLabel string) bool {
	if body == nil {
		return false
	}
	return stmtsAlwaysExitLoop(pass, body.List, loopLabel)
}

func stmtsAlwaysExitLoop(pass *analysis.Pass, stmts []ast.Stmt, loopLabel string) bool {
	for _, stmt := range stmts {
		switch s := stmt.(type) {
		case *ast.LabeledStmt:
			if stmtsAlwaysExitLoop(pass, []ast.Stmt{s.Stmt}, loopLabel) {
				return true
			}
			if stmtHasLoopContinueOrGoto(s.Stmt, loopLabel) {
				return false
			}
		case *ast.BranchStmt:
			switch s.Tok {
			case token.CONTINUE:
				if s.Label == nil || s.Label.Name == loopLabel {
					return false
				}
			case token.BREAK:
				return s.Label == nil || s.Label.Name == loopLabel
			case token.GOTO:
				return false
			default:
			}
		case *ast.ReturnStmt:
			return true
		case *ast.ExprStmt:
			if call, ok := ast.Unparen(s.X).(*ast.CallExpr); ok && isTerminatingCall(pass, call) {
				return true
			}
		case *ast.BlockStmt:
			if stmtsAlwaysExitLoop(pass, s.List, loopLabel) {
				return true
			}
			if stmtHasLoopContinueOrGoto(s, loopLabel) {
				return false
			}
		case *ast.IfStmt:
			if s.Else != nil && stmtsAlwaysExitLoop(pass, s.Body.List, loopLabel) && stmtsAlwaysExitLoop(pass, []ast.Stmt{s.Else}, loopLabel) {
				return true
			}
			if stmtHasLoopContinueOrGoto(s, loopLabel) {
				return false
			}
		default:
			if stmtHasLoopContinueOrGoto(s, loopLabel) {
				return false
			}
		}
	}
	return false
}

func stmtHasLoopContinueOrGoto(node ast.Node, loopLabel string) bool {
	found := false
	var walk func(n ast.Node, nestedLoops int)
	walk = func(n ast.Node, nestedLoops int) {
		if n == nil || found {
			return
		}
		ast.Inspect(n, func(cur ast.Node) bool {
			if cur == nil || found {
				return false
			}
			switch x := cur.(type) {
			case *ast.FuncLit:
				return false
			case *ast.ForStmt:
				if cur != n {
					walk(x.Body, nestedLoops+1)
					return false
				}
			case *ast.RangeStmt:
				if cur != n {
					walk(x.Body, nestedLoops+1)
					return false
				}
			case *ast.BranchStmt:
				switch x.Tok {
				case token.GOTO:
					found = true
					return false
				case token.CONTINUE:
					if (x.Label == nil && nestedLoops == 0) || (x.Label != nil && x.Label.Name == loopLabel) {
						found = true
						return false
					}
				default:
				}
			}
			return true
		})
	}
	walk(node, 0)
	return found
}

func constantForLoopIterations(pass *analysis.Pass, stmt *ast.ForStmt, origins *funcOrigins, curFunc *ast.FuncLit) (ast.Expr, int64, int64, bool) {
	cond, ok := ast.Unparen(stmt.Cond).(*ast.BinaryExpr)
	if !ok || !isOrderOp(cond.Op) {
		return nil, 0, 0, false
	}
	loopObj, step, ok := linearLoopStepFromPost(pass, stmt.Post, origins, curFunc)
	if !ok || step == 0 {
		return nil, 0, 0, false
	}
	loopVar, op, boundExpr, ok := splitLoopCondForObj(pass, cond, loopObj)
	if !ok || origins.addrTaken[loopObj] || (stmt.Body != nil && slices.ContainsFunc(origins.writes[loopObj], func(w intWrite) bool {
		return w.node != stmt.Post && w.node.Pos() >= stmt.Body.Pos() && w.node.Pos() < stmt.Body.End()
	})) {
		return nil, 0, 0, false
	}

	var start int64
	var initExpr ast.Expr
	if expr := loopInitExpr(stmt.Init, loopObj, pass); expr != nil {
		if v, ok := origins.resolveInt64(expr, curFunc); ok {
			start, initExpr = v, expr
		} else {
			return nil, 0, 0, false
		}
	} else if stmt.Init == nil {
		if v, ok := origins.omittedInitStart(loopObj, stmt, curFunc); ok {
			start = v
		} else {
			return nil, 0, 0, false
		}
	} else {
		return nil, 0, 0, false
	}

	boundVal, ok := origins.resolveInt64(boundExpr, curFunc)
	if !ok {
		return nil, 0, 0, false
	}

	var lo, hi, absStep int64
	var strict bool
	var refExpr ast.Expr
	var refVal int64
	switch {
	case step > 0 && (op == token.LSS || op == token.LEQ):
		lo, hi, absStep, strict, refExpr, refVal = start, boundVal, step, op == token.LSS, boundExpr, boundVal
	case step < 0 && (op == token.GTR || op == token.GEQ):
		if initExpr == nil {
			initExpr = loopVar
		}
		lo, hi, absStep, strict, refExpr, refVal = boundVal, start, -step, op == token.GTR, initExpr, start
	default:
		return nil, 0, 0, false
	}
	if strict {
		if hi <= lo {
			return nil, 0, 0, false
		}
		return refExpr, refVal, (hi - lo + absStep - 1) / absStep, true
	}
	if hi < lo {
		return nil, 0, 0, false
	}
	return refExpr, refVal, (hi-lo)/absStep + 1, true
}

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

func linearLoopStepFromPost(pass *analysis.Pass, post ast.Stmt, origins *funcOrigins, curFunc *ast.FuncLit) (types.Object, int64, bool) {
	loopObj := postUpdatedObj(pass, post)
	if loopObj == nil {
		return nil, 0, false
	}
	switch s := post.(type) {
	case *ast.IncDecStmt:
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
		switch s.Tok {
		case token.ADD_ASSIGN:
			v, ok := origins.resolveInt64(s.Rhs[0], curFunc)
			return loopObj, v, ok
		case token.SUB_ASSIGN:
			v, ok := origins.resolveInt64(s.Rhs[0], curFunc)
			return loopObj, -v, ok
		case token.ASSIGN:
			bin, ok := ast.Unparen(s.Rhs[0]).(*ast.BinaryExpr)
			if !ok {
				return nil, 0, false
			}
			isLoop := func(e ast.Expr) bool {
				id, ok := ast.Unparen(e).(*ast.Ident)
				return ok && pass.TypesInfo.ObjectOf(id) == loopObj
			}
			switch bin.Op {
			case token.ADD:
				if isLoop(bin.X) {
					v, ok := origins.resolveInt64(bin.Y, curFunc)
					return loopObj, v, ok
				}
				if isLoop(bin.Y) {
					v, ok := origins.resolveInt64(bin.X, curFunc)
					return loopObj, v, ok
				}
			case token.SUB:
				if isLoop(bin.X) {
					v, ok := origins.resolveInt64(bin.Y, curFunc)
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

func isByteOrSizeLoop(pass *analysis.Pass, boundExpr ast.Expr, bound int64, body *ast.BlockStmt) bool {
	if boundExpr == nil || exprHasIdentWord(boundExpr, rowCountWords) {
		return false
	}
	if exprHasIdentWord(boundExpr, explicitByteWords) {
		return true
	}
	if bound <= maxUncheckedPowerOfTwo && bodyOnlyWritesImagePixels(pass, body) {
		return true
	}
	if hasShiftOr1024(pass, boundExpr) || (bound >= 1024 && (bound&(bound-1)) == 0) {
		return bound <= maxUncheckedPowerOfTwo || bodyWritesBytes(pass, body)
	}
	return false
}

func hasShiftOr1024(pass *analysis.Pass, expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		if bin, ok := n.(*ast.BinaryExpr); ok {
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
		}
		return true
	})
	return found
}

func bodyOnlyWritesImagePixels(pass *analysis.Pass, body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	wrotePixel, hasOtherCall := false, false
	ast.Inspect(body, func(n ast.Node) bool {
		if hasOtherCall {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if isImagePixelSetCall(pass, call) {
			wrotePixel = true
			return true
		}
		if tv, ok := pass.TypesInfo.Types[call.Fun]; ok && tv.IsType() {
			return true
		}
		hasOtherCall = true
		return false
	})
	return wrotePixel && !hasOtherCall
}

func isImagePixelSetCall(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return false
	}
	switch sel.Sel.Name {
	case "Set", "SetRGBA", "SetNRGBA", "SetRGBA64", "SetNRGBA64",
		"SetGray", "SetGray16", "SetAlpha", "SetAlpha16", "SetColorIndex", "SetCMYK":
	default:
		return false
	}
	selection := pass.TypesInfo.Selections[sel]
	if selection == nil {
		return false
	}
	m, ok := selection.Obj().(*types.Func)
	return ok && m.Pkg() != nil && (m.Pkg().Path() == "image" || m.Pkg().Path() == "image/draw")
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
				if idx, ok := ast.Unparen(lhs).(*ast.IndexExpr); ok && isByteSliceOrArray(pass.TypesInfo.TypeOf(idx.X)) {
					found = true
					return false
				}
			}
		case *ast.CallExpr:
			if sel, ok := ast.Unparen(node.Fun).(*ast.SelectorExpr); ok {
				switch sel.Sel.Name {
				case "Write", "WriteByte", "WriteRune", "WriteString":
					if pkg, name, _, ok := namedTypeInfo(pass.TypesInfo.TypeOf(sel.X)); ok &&
						(pkg+"."+name == "bytes.Buffer" || pkg+"."+name == "strings.Builder" || pkg+"."+name == "bufio.Writer") {
						found = true
						return false
					}
				}
			}
			if id, ok := ast.Unparen(node.Fun).(*ast.Ident); ok {
				if b, ok := pass.TypesInfo.Uses[id].(*types.Builtin); ok && b.Name() == "append" &&
					len(node.Args) > 0 && isByteSliceOrArray(pass.TypesInfo.TypeOf(node.Args[0])) {
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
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
	if pExpr, ok := parent.(ast.Expr); ok {
		if _, isStr := constantString(pass, pExpr); isStr {
			return
		}
	}
	var pkgConst *types.Const
	if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
		if c, ok := pass.TypesInfo.Uses[id].(*types.Const); ok {
			if (c.Pos() >= fnBody.Pos() && c.Pos() <= fnBody.End()) || reportedConsts[c] {
				return
			}
			pkgConst = c
		}
	}
	sql, ok := constantString(pass, expr)
	if !ok {
		return
	}
	if kind, bound, ok := largeSQLGeneratorBound(sql); ok {
		if pkgConst != nil {
			reportedConsts[pkgConst] = true
		}
		reportf(expr.Pos(), "SQL %s generates %d rows in a Test function; use injectable small page/batch sizes in Test* or move to func Benchmark*", kind, bound)
	}
}

type namedCTE struct {
	name, firstCol, body, identBody     string
	nameQuoted, firstColQuoted, hasCols bool
}

func largeSQLGeneratorBound(sql string) (string, int64, bool) {
	// Masking only adds spaces, so a generator keyword must be in the text.
	if !astutil.MayContainFold(sql, "generate_series") && !astutil.MayContainFold(sql, "recursive") {
		return "", 0, false
	}
	masked := sqlmask.Mask(sql, true)
	var maxGen int64
	for _, m := range generateSeriesRE.FindAllStringSubmatch(masked, -1) {
		start, err1 := parseSQLInt(m[1])
		stop, err2 := parseSQLInt(m[2])
		step := int64(1)
		var err3 error
		if m[3] != "" {
			step, err3 = parseSQLInt(m[3])
		}
		if err1 == nil && err2 == nil && err3 == nil && step > 0 && stop >= start {
			maxGen = max(maxGen, (stop-start)/step+1)
		}
	}
	if maxGen >= largeLoopBound {
		return "generate_series", maxGen, true
	}

	locs := withRecursiveRE.FindAllStringIndex(masked, -1)
	if len(locs) == 0 {
		return "", 0, false
	}
	identMasked := sqlmask.Mask(sql, false)
	var maxRec int64
	for i, loc := range locs {
		end := len(masked)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		ctes, rest := parseRecursiveCTEBodies(masked[loc[1]:end], identMasked[loc[1]:end])
		for _, cte := range ctes {
			maxRec = max(maxRec, recursiveCTERows(cte, rest))
		}
	}
	if maxRec >= largeLoopBound {
		return "WITH RECURSIVE", maxRec, true
	}
	return "", 0, false
}

func parseRecursiveCTEBodies(maskedSeg, identSeg string) (ctes []namedCTE, tail string) {
	pos := 0
	for pos < len(maskedSeg) {
		pos = skipSpaces(identSeg, pos)
		var cte namedCTE
		if ident, nextPos, quoted, ok := readSQLIdent(identSeg, pos); ok {
			cte.name, cte.nameQuoted, pos = ident, quoted, nextPos
		}
		pos = skipSpaces(maskedSeg, pos)
		if pos < len(maskedSeg) && maskedSeg[pos] == '(' {
			if colClose := sqlmask.MatchParen(maskedSeg, pos); colClose > pos {
				cte.hasCols = true
				if col, _, colQuoted, ok := readSQLIdent(identSeg, skipSpaces(identSeg, pos+1)); ok {
					cte.firstCol, cte.firstColQuoted = col, colQuoted
				}
				pos = colClose + 1
			}
		}
		asIdx := findASOpenParen(maskedSeg, pos)
		if asIdx < 0 {
			break
		}
		closeIdx := sqlmask.MatchParen(maskedSeg, asIdx)
		if closeIdx < 0 {
			break
		}
		cte.body, cte.identBody = maskedSeg[asIdx+1:closeIdx], identSeg[asIdx+1:closeIdx]
		ctes = append(ctes, cte)
		pos = skipSpaces(maskedSeg, closeIdx+1)
		if pos < len(maskedSeg) && maskedSeg[pos] == ',' {
			pos++
			continue
		}
		break
	}
	return ctes, maskedSeg[pos:findTopLevelSemicolon(maskedSeg, pos)]
}

func recursiveCTERows(cte namedCTE, outerStmt string) int64 {
	unionLoc := unionSplitRE.FindStringIndex(cte.body)
	if unionLoc == nil {
		return 0
	}
	seedPart, seedIdentPart := cte.body[:unionLoc[0]], cte.identBody[:unionLoc[0]]
	recPart, recIdentPart := cte.body[unionLoc[1]:], cte.identBody[unionLoc[1]:]

	if cte.name == "" || !recPartReferencesOnlySelf(recPart, recIdentPart, cte.name, cte.nameQuoted) {
		return 0
	}
	start, seedAlias, seedAliasQuoted, multiCol, ok := parseRecursiveSeed(seedPart, seedIdentPart)
	if !ok {
		return 0
	}
	counterCol, step, ok := parseRecursiveStep(recPart)
	if !ok || step <= 0 {
		return 0
	}
	switch {
	case cte.hasCols:
		if cte.firstCol == "" || !sqlCTENameMatches(cte.firstCol, cte.firstColQuoted, counterCol, false) {
			return 0
		}
	case seedAlias != "":
		if !sqlCTENameMatches(seedAlias, seedAliasQuoted, counterCol, false) {
			return 0
		}
	case multiCol:
		return 0
	}

	var rows int64
	hasWhereBound := false
	if whereExpr, ok := extractTopLevelWhere(recPart); ok {
		r, bounded, uncertain := parseWhereOr(whereExpr, counterCol, start, step)
		if uncertain {
			return 0
		}
		rows, hasWhereBound = r, bounded
	}
	if hasWhereBound {
		recLimit, hasRecLimit, uncertain := minSQLLimit(recPart)
		if uncertain {
			return 0
		}
		if hasRecLimit && recLimit < rows {
			return recLimit
		}
		return rows
	}
	limit, hasLimit, uncertain := minSQLLimit(recPart, outerStmt)
	if uncertain || !hasLimit {
		return 0
	}
	return limit
}

func readSQLIdent(s string, pos int) (ident string, next int, quoted, ok bool) {
	if pos >= len(s) {
		return "", pos, false, false
	}
	if ch := s[pos]; ch == '"' || ch == '`' || ch == '[' {
		closing := ch
		if closing == '[' {
			closing = ']'
		}
		var b strings.Builder
		for i := pos + 1; i < len(s); i++ {
			if s[i] == closing {
				if i+1 < len(s) && s[i+1] == closing {
					b.WriteByte(closing)
					i++
					continue
				}
				return b.String(), i + 1, true, true
			}
			b.WriteByte(s[i])
		}
		return "", pos, false, false
	}
	if !isSQLIdentStart(s[pos]) {
		return "", pos, false, false
	}
	end := pos + 1
	for end < len(s) && isSQLIdentPart(s[end]) {
		end++
	}
	return s[pos:end], end, false, true
}

func sqlCTENameMatches(name string, nameQuoted bool, ref string, refQuoted bool) bool {
	if nameQuoted || refQuoted {
		return name == ref
	}
	return strings.EqualFold(name, ref)
}

func parseRecursiveSeed(maskedSeed, identSeed string) (start int64, alias string, aliasQuoted, multiCol, ok bool) {
	m := recursiveSeedStartRE.FindStringSubmatchIndex(maskedSeed)
	if len(m) != 4 || (m[1] < len(maskedSeed) && (maskedSeed[m[1]] == '.' || isSQLIdentPart(maskedSeed[m[1]]))) {
		return 0, "", false, false, false
	}
	v, err := parseSQLInt(maskedSeed[m[2]:m[3]])
	if err != nil {
		return 0, "", false, false, false
	}
	pos := skipSpaces(identSeed, m[1])
	if pos < len(maskedSeed) {
		if maskedSeed[pos] == ',' || maskedSeed[pos] == ')' {
			return v, "", false, maskedSeed[pos] == ',', true
		}
		word, next, quoted, idOK := readSQLIdent(identSeed, pos)
		if !idOK || (!quoted && (strings.EqualFold(word, "from") || strings.EqualFold(word, "where"))) {
			return 0, "", false, false, false
		}
		if !quoted && strings.EqualFold(word, "as") {
			if word, next, quoted, idOK = readSQLIdent(identSeed, skipSpaces(identSeed, next)); !idOK {
				return 0, "", false, false, false
			}
		}
		alias, aliasQuoted, pos = word, quoted, skipSpaces(maskedSeed, next)
		if pos < len(maskedSeed) {
			if maskedSeed[pos] == ',' {
				multiCol = true
			} else if maskedSeed[pos] != ')' {
				return 0, "", false, false, false
			}
		}
	}
	return v, alias, aliasQuoted, multiCol, true
}

func recPartReferencesOnlySelf(recMasked, recIdent, cteName string, cteQuoted bool) bool {
	inFrom, expectRel, matchedSelf := false, false, false
	relCount := 0
	for i := 0; i < len(recMasked); {
		ch := recMasked[i]
		if ch == '(' {
			if inFrom && expectRel {
				relCount++
				expectRel = false
			}
			closeIdx := sqlmask.MatchParen(recMasked, i)
			if closeIdx < 0 {
				break
			}
			i = closeIdx + 1
			continue
		}
		if ch == ';' {
			break
		}
		if inFrom && ch == ',' {
			return false
		}
		if inFrom && expectRel {
			if j := skipSpaces(recIdent, i); j != i {
				i = j
				continue
			}
			ident, next, quoted, ok := readSQLIdent(recIdent, i)
			if !ok {
				expectRel = false
				i++
				continue
			}
			if !quoted && (strings.EqualFold(ident, "only") || strings.EqualFold(ident, "lateral")) {
				i = next
				continue
			}
			relCount++
			if relCount > 1 {
				return false
			}
			expectRel = false
			after := skipSpaces(recIdent, next)
			if after < len(recIdent) && recIdent[after] == '.' {
				after = skipSpaces(recIdent, after+1)
				if _, next2, _, ok2 := readSQLIdent(recIdent, after); ok2 {
					i = next2
				} else {
					i = after
				}
				continue
			}
			if after < len(recIdent) && recIdent[after] == '(' {
				i = next
				continue
			}
			if sqlCTENameMatches(cteName, cteQuoted, ident, quoted) {
				matchedSelf = true
			}
			i = next
			continue
		}
		if isSQLIdentStart(ch) {
			word, next, _, _ := readSQLIdent(recMasked, i)
			i = next
			if !inFrom {
				if strings.EqualFold(word, "from") {
					inFrom, expectRel = true, true
				}
				continue
			}
			switch strings.ToLower(word) {
			case "where", "group", "having", "order", "limit", "offset", "fetch", "union", "intersect", "except", "window", "returning":
				return matchedSelf && relCount == 1
			case "join":
				return false
			}
			continue
		}
		i++
	}
	return matchedSelf && relCount == 1
}

func scanTopLevelWords(s string, fn func(word string, start, end int) bool) {
	for i := 0; i < len(s); {
		switch ch := s[i]; {
		case ch == '(':
			closeIdx := sqlmask.MatchParen(s, i)
			if closeIdx < 0 {
				return
			}
			i = closeIdx + 1
		case ch == ';':
			if !fn(";", i, i+1) {
				return
			}
			i++
		case isSQLIdentStart(ch):
			word, j, _, _ := readSQLIdent(s, i)
			if !fn(word, i, j) {
				return
			}
			i = j
		default:
			i++
		}
	}
}

func extractTopLevelWhere(s string) (string, bool) {
	whereEnd, clauseEnd := -1, len(s)
	scanTopLevelWords(s, func(word string, start, end int) bool {
		if whereEnd < 0 {
			if strings.EqualFold(word, "where") {
				whereEnd = end
			}
			return true
		}
		switch strings.ToLower(word) {
		case ";", "group", "having", "order", "limit", "offset", "fetch", "union", "intersect", "except":
			clauseEnd = start
			return false
		}
		return true
	})
	if whereEnd >= 0 {
		return s[whereEnd:clauseEnd], true
	}
	return "", false
}

func splitTopLevelKeyword(s, keyword string) []string {
	var parts []string
	partStart := 0
	scanTopLevelWords(s, func(word string, start, end int) bool {
		if strings.EqualFold(word, keyword) {
			parts = append(parts, s[partStart:start])
			partStart = end
		}
		return true
	})
	return append(parts, s[partStart:])
}

func parseWhereOr(s, counterCol string, start, step int64) (rows int64, bounded, uncertain bool) {
	for _, br := range splitTopLevelKeyword(s, "or") {
		r, b, u := parseWhereAnd(br, counterCol, start, step)
		if u || !b {
			return 0, false, u
		}
		if !bounded || r > rows {
			rows, bounded = r, true
		}
	}
	return rows, bounded, false
}

func parseWhereAnd(s, counterCol string, start, step int64) (rows int64, bounded, uncertain bool) {
	for _, cj := range splitTopLevelKeyword(s, "and") {
		r, b, u := parseWhereAtom(cj, counterCol, start, step)
		if u {
			return 0, false, true
		}
		if b && (!bounded || r < rows) {
			rows, bounded = r, true
		}
	}
	return rows, bounded, false
}

func parseWhereAtom(s, counterCol string, start, step int64) (rows int64, bounded, uncertain bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false, true
	}
	if len(s) >= 2 && s[0] == '(' && sqlmask.MatchParen(s, 0) == len(s)-1 {
		return parseWhereOr(strings.TrimSpace(s[1:len(s)-1]), counterCol, start, step)
	}
	var lowLit string
	var strictLow bool
	if m := standaloneWhereColRE.FindStringSubmatch(s); len(m) == 4 && strings.EqualFold(m[1], counterCol) {
		if m[2] == "<" || m[2] == "<=" {
			stop, err := parseSQLInt(m[3])
			if err != nil {
				return 0, false, true
			}
			if m[2] == "<" {
				if stop <= start {
					return 1, true, false
				}
				return (stop-start-1)/step + 2, true, false
			}
			if stop < start {
				return 1, true, false
			}
			return (stop-start)/step + 2, true, false
		}
		lowLit, strictLow = m[3], m[2] == ">"
	} else if m := standaloneWhereRevRE.FindStringSubmatch(s); len(m) == 4 && strings.EqualFold(m[3], counterCol) {
		lowLit, strictLow = m[1], m[2] == "<"
	}
	if lowLit != "" {
		if low, err := parseSQLInt(lowLit); err == nil && (start > low || (!strictLow && start == low)) {
			return 0, false, false
		}
	}
	return 0, false, true
}

func parseRecursiveStep(recPart string) (col string, step int64, ok bool) {
	if m := recursiveStepColPlusRE.FindStringSubmatch(recPart); len(m) == 3 {
		if v, err := parseSQLInt(m[2]); err == nil && v > 0 {
			return m[1], v, true
		}
	}
	if m := recursiveStepPlusColRE.FindStringSubmatch(recPart); len(m) == 3 {
		if v, err := parseSQLInt(m[1]); err == nil && v > 0 {
			return m[2], v, true
		}
	}
	return "", 0, false
}

func minSQLLimit(parts ...string) (minLim int64, found, uncertain bool) {
	for _, p := range parts {
		scanTopLevelWords(p, func(word string, start, _ int) bool {
			if !strings.EqualFold(word, "limit") {
				return true
			}
			tail := p[start:]
			m := recursiveLimitNumRE.FindStringSubmatchIndex(tail)
			if len(m) != 4 {
				uncertain = true
				return false
			}
			after := tail[m[1]:]
			rest := strings.TrimLeft(after, " \t\n\r")
			if (len(after) > 0 && (after[0] == '.' || isSQLIdentPart(after[0]))) ||
				(len(rest) > 0 && strings.IndexByte("+-*/%<>&|^:(", rest[0]) >= 0) {
				uncertain = true
				return false
			}
			lim, err := parseSQLInt(tail[m[2]:m[3]])
			if err != nil || lim < 0 {
				uncertain = true
				return false
			}
			if !found || lim < minLim {
				minLim, found = lim, true
			}
			return true
		})
		if uncertain {
			return 0, false, true
		}
	}
	return minLim, found, false
}

func findASOpenParen(s string, start int) int {
	res := -1
	scanTopLevelWords(s[start:], func(word string, _, end int) bool {
		if word == ";" {
			return false
		}
		if !strings.EqualFold(word, "as") {
			return true
		}
		k := start + end
		for {
			k = skipSpaces(s, k)
			kw, wEnd, _, ok := readSQLIdent(s, k)
			if !ok || (!strings.EqualFold(kw, "not") && !strings.EqualFold(kw, "materialized")) {
				break
			}
			k = wEnd
		}
		if k < len(s) && s[k] == '(' {
			res = k
		}
		return false
	})
	return res
}

func findTopLevelSemicolon(s string, start int) int {
	end := len(s)
	scanTopLevelWords(s[start:], func(word string, idx, _ int) bool {
		if word == ";" {
			end = start + idx
			return false
		}
		return true
	})
	return end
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

func isSQLIdentPart(b byte) bool { return isSQLIdentStart(b) || (b >= '0' && b <= '9') }
func parseSQLInt(s string) (int64, error) {
	return strconv.ParseInt(strings.ReplaceAll(s, "_", ""), 10, 64)
}

func isScaleDrillName(name string) bool {
	return hasAnyWord(strings.TrimPrefix(name, "Test"), scaleDrillWords)
}

func splitWords(name string) []string {
	runes := []rune(name)
	var words []string
	start := 0
	for i := 1; i <= len(runes); i++ {
		if i < len(runes) && !wordBoundary(runes, i) {
			continue
		}
		if word := strings.ToLower(strings.Trim(string(runes[start:i]), "_")); word != "" {
			words = append(words, word)
		}
		start = i
	}
	return words
}

func wordBoundary(runes []rune, i int) bool {
	prev, cur := runes[i-1], runes[i]
	return prev == '_' || cur == '_' ||
		unicode.IsDigit(prev) != unicode.IsDigit(cur) ||
		(unicode.IsUpper(cur) && (!unicode.IsUpper(prev) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))))
}

func isTestFunc(pass *analysis.Pass, fn *ast.FuncDecl) bool {
	name := fn.Name.Name
	if fn.Recv != nil || !strings.HasPrefix(name, "Test") {
		return false
	}
	if len(name) > len("Test") {
		if r, _ := utf8.DecodeRuneInString(name[len("Test"):]); unicode.IsLower(r) {
			return false
		}
	}
	obj, ok := pass.TypesInfo.Defs[fn.Name].(*types.Func)
	if !ok {
		return false
	}
	sig, ok := obj.Type().(*types.Signature)
	return ok && sig.Params().Len() == 1 && sig.Results().Len() == 0 && isTestingType(sig.Params().At(0).Type(), "T")
}

func namedTypeInfo(typ types.Type) (pkgPath, name string, isPtr, ok bool) {
	if typ == nil {
		return "", "", false, false
	}
	typ = types.Unalias(typ)
	if ptr, pOK := typ.(*types.Pointer); pOK {
		isPtr = true
		typ = types.Unalias(ptr.Elem())
	}
	named, nOK := typ.(*types.Named)
	if !nOK || named.Obj().Pkg() == nil {
		return "", "", false, false
	}
	return named.Obj().Pkg().Path(), named.Obj().Name(), isPtr, true
}

func isTestingType(typ types.Type, names ...string) bool {
	pkg, name, isPtr, ok := namedTypeInfo(typ)
	if !ok || pkg != "testing" || !slices.Contains(names, name) {
		return false
	}
	return (name == "T") == isPtr
}

func testingParamObj(pass *analysis.Pass, params *ast.FieldList) types.Object {
	if params == nil {
		return nil
	}
	for _, field := range params.List {
		for _, name := range field.Names {
			if obj := pass.TypesInfo.Defs[name]; name.Name != "_" && obj != nil && isTestingType(obj.Type(), "T", "TB") {
				return obj
			}
		}
	}
	return nil
}

func testingCallReceiver(pass *analysis.Pass, call *ast.CallExpr) (recv ast.Expr, argOffset int) {
	if recv := methodReceiver(pass, call); recv != nil {
		return recv, 0
	}
	if len(call.Args) > 0 {
		return call.Args[0], 1
	}
	return nil, 0
}

func isTestingMethod(pass *analysis.Pass, call *ast.CallExpr, names ...string) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || !slices.Contains(names, sel.Sel.Name) {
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
	return op == token.LSS || op == token.LEQ || op == token.GTR || op == token.GEQ
}

func isNamedTypeMethod(pass *analysis.Pass, call *ast.CallExpr, pkgPath, typeName string, names ...string) bool {
	if !astutil.IsPackageFunc(pass, call, pkgPath, names...) {
		return false
	}
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return false
	}
	pkg, name, _, ok := namedTypeInfo(sig.Recv().Type())
	return ok && pkg == pkgPath && name == typeName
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
	if !ok || tv.Value == nil || (tv.Value.Kind() != constant.Int && tv.Value.Kind() != constant.Float) {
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
