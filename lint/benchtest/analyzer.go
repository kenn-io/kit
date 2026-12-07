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
	// largeTruncateBytes caps sparse file Truncate fixtures in Test* functions.
	largeTruncateBytes int64 = 16 << 20
)

var (
	generateSeriesRE     = regexp.MustCompile(`(?i)\bgenerate_series\s*\(\s*([0-9_]+)\s*,\s*([0-9_]+)(?:\s*,\s*([0-9_]+))?\s*\)`)
	withRecursiveRE      = regexp.MustCompile(`(?i)\bwith\s+recursive\b`)
	unionSplitRE         = regexp.MustCompile(`(?i)\bunion(?:\s+all)?\b`)
	recursiveSeedStartRE = regexp.MustCompile(`(?i)^\s*(?:values\s*\(\s*|select\s+)([0-9_]+)`)
	// recursiveStepColPlusRE and recursiveStepPlusColRE match a linear positive
	// additive step (`col + N` or `N + col`) as the first projected column in
	// the recursive member, excluding multiplicative or compound expressions.
	recursiveStepColPlusRE = regexp.MustCompile(`(?i)(?:values\s*\(\s*|\bselect\s+)(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)\s*\+\s*([0-9_]+)(?:\s+(?:as\s+)?[a-z_][a-z0-9_]*)?\s*(?:,|\)|\bfrom\b|$)`)
	recursiveStepPlusColRE = regexp.MustCompile(`(?i)(?:values\s*\(\s*|\bselect\s+)([0-9_]+)\s*\+\s*(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)(?:\s+(?:as\s+)?[a-z_][a-z0-9_]*)?\s*(?:,|\)|\bfrom\b|$)`)
	// standaloneWhereBoundRE matches one standalone literal upper bound atom,
	// rejecting compound arithmetic bounds such as `x < 1000 / 100`.
	standaloneWhereBoundRE = regexp.MustCompile(`(?i)^(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)\s*(<=|<)\s*([0-9_]+)$`)
	// standaloneWhereLowerRE and standaloneWhereRevLowerRE match literal lower
	// bounds (`x > K`, `x >= K`, `K < x`, `K <= x`) so bounds already satisfied
	// by the seed value do not suppress reporting.
	standaloneWhereLowerRE    = regexp.MustCompile(`(?i)^(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)\s*(>=|>)\s*([0-9_]+)$`)
	standaloneWhereRevLowerRE = regexp.MustCompile(`(?i)^([0-9_]+)\s*(<=|<)\s*(?:[a-z_][a-z0-9_]*\.)?([a-z_][a-z0-9_]*)$`)
	recursiveLimitNumRE       = regexp.MustCompile(`(?i)^limit\s+([0-9_]+)`)
)

func run(pass *analysis.Pass) (any, error) {
	if !slices.ContainsFunc(pass.Files, func(f *ast.File) bool { return astutil.IsTestFile(pass, f) }) {
		return nil, nil
	}
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	inBubble := bubble.Checker(pass, insp)

	var testFuncs []*ast.FuncDecl
	helperDecls := map[types.Object]*ast.FuncDecl{}
	var helperOrder []types.Object

	insp.Preorder([]ast.Node{(*ast.FuncDecl)(nil)}, func(n ast.Node) {
		fn := n.(*ast.FuncDecl)
		if !astutil.IsTestFile(pass, fn) || fn.Body == nil {
			return
		}
		if isTestFunc(pass, fn) {
			testFuncs = append(testFuncs, fn)
			return
		}
		if isNonHelperTestDecl(fn) {
			return
		}
		if obj := pass.TypesInfo.Defs[fn.Name]; obj != nil {
			helperDecls[obj] = fn
			helperOrder = append(helperOrder, obj)
		}
	})

	testSigs := make(map[*ast.FuncDecl]testSignals, len(testFuncs))
	var reach helperReach
	exemptReturnedLits := map[*ast.FuncLit]bool{}
	bubbleReturnedLits := map[*ast.FuncLit]bool{}
	if len(testFuncs) > 0 {
		reach = reachableTestHelpers(pass, testFuncs, helperDecls, inBubble)
		for lit := range reach.returnedLits {
			if !reach.returnedLitOutsideTiming[lit] {
				exemptReturnedLits[lit] = true
			}
			if !reach.returnedLitOutsideBubble[lit] {
				bubbleReturnedLits[lit] = true
			}
		}
	}

	for _, fn := range testFuncs {
		testSigs[fn] = checkTestFunc(pass, fn, inBubble, exemptReturnedLits, bubbleReturnedLits)
	}

	if len(testFuncs) > 0 && len(helperDecls) > 0 {
		helperSigs := make(map[types.Object]testSignals, len(helperOrder))
		for _, obj := range helperOrder {
			if !reach.reachable[obj] {
				continue
			}
			fn := helperDecls[obj]
			if fn == nil || fn.Body == nil {
				continue
			}
			helperBubble := inBubble
			if !reach.outsideBubble[obj] {
				helperBubble = func(ast.Node) bool { return true }
			}
			helperSigs[obj] = checkHelperFunc(pass, fn, helperBubble, !reach.outsideTimingExempt[obj], exemptReturnedLits, bubbleReturnedLits)
		}
		for _, fn := range testFuncs {
			sig := testSigs[fn]
			for obj := range reach.testHelpers[fn] {
				if helperSigs[obj].hasEnvSkip {
					sig.hasEnvSkip = true
				}
			}
			for obj := range reach.testHelpersOutsideTiming[fn] {
				if helperSigs[obj].hasTimedMeasure {
					sig.hasTimedMeasure = true
				}
			}
			testSigs[fn] = sig
		}
	}

	for _, fn := range testFuncs {
		reportTestSignals(pass, fn, testSigs[fn])
	}
	return nil, nil
}

// isNonHelperTestDecl reports top-level Benchmark*, Fuzz*, Example*, TestMain,
// and lowercase-Test* declarations that should not be treated as Test* helpers.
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

type helperEdge struct {
	target    types.Object
	retLit    *ast.FuncLit
	inBubble  bool
	inPolling bool
}

type helperReach struct {
	reachable                map[types.Object]bool
	outsideBubble            map[types.Object]bool
	outsideTimingExempt      map[types.Object]bool
	returnedLits             map[*ast.FuncLit]bool
	returnedLitOutsideBubble map[*ast.FuncLit]bool
	returnedLitOutsideTiming map[*ast.FuncLit]bool
	testHelpers              map[*ast.FuncDecl]map[types.Object]bool
	testHelpersOutsideTiming map[*ast.FuncDecl]map[types.Object]bool
}

type helperSummary struct {
	edges       []helperEdge
	returnEdges [][]helperEdge
}

func equalReturnEdges(a, b [][]helperEdge) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if len(a[i]) != len(b[i]) {
			return false
		}
		for _, e := range a[i] {
			if !slices.Contains(b[i], e) {
				return false
			}
		}
	}
	return true
}

// reachableTestHelpers finds all package-local *_test.go helpers reachable from
// each func Test*(t *testing.T), tracking whether each helper can be reached
// outside a testing/synctest bubble and whether it can be reached outside both
// a bubble and a testify polling callback.
func reachableTestHelpers(
	pass *analysis.Pass,
	testFuncs []*ast.FuncDecl,
	helpers map[types.Object]*ast.FuncDecl,
	inBubble func(ast.Node) bool,
) helperReach {
	reach := helperReach{
		reachable:                map[types.Object]bool{},
		outsideBubble:            map[types.Object]bool{},
		outsideTimingExempt:      map[types.Object]bool{},
		returnedLits:             map[*ast.FuncLit]bool{},
		returnedLitOutsideBubble: map[*ast.FuncLit]bool{},
		returnedLitOutsideTiming: map[*ast.FuncLit]bool{},
		testHelpers:              make(map[*ast.FuncDecl]map[types.Object]bool, len(testFuncs)),
		testHelpersOutsideTiming: make(map[*ast.FuncDecl]map[types.Object]bool, len(testFuncs)),
	}
	helperReturns := map[types.Object][][]helperEdge{}
	edgeCache := map[*ast.BlockStmt][]helperEdge{}
	// Compute helper summaries to a fixed point so factory chains converge
	// (`makeOuter() -> makeInner() -> pollingHelper`).
	for {
		changed := false
		for obj, fn := range helpers {
			if fn.Body == nil {
				continue
			}
			s := collectBodyHelperSummary(pass, fn, helpers, helperReturns, inBubble)
			edgeCache[fn.Body] = s.edges
			if !equalReturnEdges(helperReturns[obj], s.returnEdges) {
				helperReturns[obj] = s.returnEdges
				changed = true
			}
		}
		if !changed {
			break
		}
	}
	edgesOf := func(fn *ast.FuncDecl) []helperEdge {
		if fn == nil || fn.Body == nil {
			return nil
		}
		if edges, ok := edgeCache[fn.Body]; ok {
			return edges
		}
		edges := collectBodyHelperSummary(pass, fn, helpers, helperReturns, inBubble).edges
		edgeCache[fn.Body] = edges
		return edges
	}

	// Compute per-test helper reachability over the cached edge graph and union
	// into the package-wide sets so both global helper checks and per-test
	// signal propagation use a single traversal per test.
	type testVisit struct {
		fn            *ast.FuncDecl
		outsideBubble bool
		outsideTiming bool
	}
	for _, fn := range testFuncs {
		allReached := map[types.Object]bool{}
		outsideBubbleReached := map[types.Object]bool{}
		outsideTimingReached := map[types.Object]bool{}
		tQueue := []testVisit{{fn: fn, outsideBubble: true, outsideTiming: true}}
		for len(tQueue) > 0 {
			cur := tQueue[0]
			tQueue = tQueue[1:]
			for _, e := range edgesOf(cur.fn) {
				edgeOutsideBubble := cur.outsideBubble && !e.inBubble
				edgeOutsideTiming := cur.outsideTiming && !e.inBubble && !e.inPolling
				if e.retLit != nil {
					reach.returnedLits[e.retLit] = true
					if edgeOutsideBubble {
						reach.returnedLitOutsideBubble[e.retLit] = true
					}
					if edgeOutsideTiming {
						reach.returnedLitOutsideTiming[e.retLit] = true
					}
					continue
				}
				target := helpers[e.target]
				if target == nil {
					continue
				}
				wasAll := allReached[e.target]
				wasOutsideBubble := outsideBubbleReached[e.target]
				wasOutsideTiming := outsideTimingReached[e.target]
				allReached[e.target] = true
				if edgeOutsideBubble {
					outsideBubbleReached[e.target] = true
				}
				if edgeOutsideTiming {
					outsideTimingReached[e.target] = true
				}
				if !wasAll || (edgeOutsideBubble && !wasOutsideBubble) || (edgeOutsideTiming && !wasOutsideTiming) {
					tQueue = append(tQueue, testVisit{
						fn:            target,
						outsideBubble: outsideBubbleReached[e.target],
						outsideTiming: outsideTimingReached[e.target],
					})
				}
			}
		}
		for obj := range allReached {
			reach.reachable[obj] = true
		}
		for obj := range outsideBubbleReached {
			reach.outsideBubble[obj] = true
		}
		for obj := range outsideTimingReached {
			reach.outsideTimingExempt[obj] = true
		}
		reach.testHelpers[fn] = allReached
		reach.testHelpersOutsideTiming[fn] = outsideTimingReached
	}

	return reach
}

type helperRef struct {
	helpers  map[types.Object]bool
	retEdges []helperEdge
}

func (r *helperRef) clone() *helperRef {
	if r == nil {
		return nil
	}
	return &helperRef{
		helpers:  maps.Clone(r.helpers),
		retEdges: slices.Clone(r.retEdges),
	}
}

func (r *helperRef) mergeFrom(other *helperRef) bool {
	if other == nil {
		return false
	}
	changed := false
	for h := range other.helpers {
		if !r.helpers[h] {
			if r.helpers == nil {
				r.helpers = map[types.Object]bool{}
			}
			r.helpers[h] = true
			changed = true
		}
	}
	for _, re := range other.retEdges {
		if !slices.Contains(r.retEdges, re) {
			r.retEdges = append(r.retEdges, re)
			changed = true
		}
	}
	return changed
}

func (r *helperRef) empty() bool {
	return r == nil || (len(r.helpers) == 0 && len(r.retEdges) == 0)
}

func isFuncTypeExpr(pass *analysis.Pass, expr ast.Expr) bool {
	if tv, ok := pass.TypesInfo.Types[expr]; ok && tv.Type != nil {
		_, isSig := tv.Type.Underlying().(*types.Signature)
		return isSig
	}
	return false
}

func mergeReturnSlots(dstRefs *[]*helperRef, dstLits *[][]*ast.FuncLit, srcRefs []*helperRef, srcLits [][]*ast.FuncLit) {
	if len(srcRefs) > 0 {
		out := make([]*helperRef, max(len(*dstRefs), len(srcRefs)))
		copy(out, *dstRefs)
		for i, ref := range srcRefs {
			if ref == nil || ref.empty() {
				continue
			}
			if out[i] == nil {
				out[i] = ref.clone()
			} else {
				out[i].mergeFrom(ref)
			}
		}
		*dstRefs = out
	}
	if len(srcLits) > 0 {
		out := make([][]*ast.FuncLit, max(len(*dstLits), len(srcLits)))
		copy(out, *dstLits)
		for i, lits := range srcLits {
			for _, lit := range lits {
				if lit != nil && !slices.Contains(out[i], lit) {
					out[i] = append(out[i], lit)
				}
			}
		}
		*dstLits = out
	}
}

func collectBodyHelperSummary(
	pass *analysis.Pass,
	fn *ast.FuncDecl,
	helpers map[types.Object]*ast.FuncDecl,
	helperReturns map[types.Object][][]helperEdge,
	inBubble func(ast.Node) bool,
) helperSummary {
	edgeSet := map[helperEdge]bool{}
	fc := &funcChecker{
		pass:            pass,
		fnBody:          fn.Body,
		inBubble:        inBubble,
		origins:         collectFuncOrigins(pass, fn.Body),
		invokedClosures: map[*ast.FuncLit]bool{},
		activeClosures:  map[*ast.FuncLit]bool{},
		uncalledQueued:  map[*ast.FuncLit]bool{},
		helpers:         helpers,
		helperReturns:   helperReturns,
		activeEdges:     edgeSet,
		callReturnRefs:  map[*ast.CallExpr][]*helperRef{},
		callReturnLits:  map[*ast.CallExpr][][]*ast.FuncLit{},
	}
	state := newWallState()
	scope := newInvScope(testingParamObj(pass, fn.Type.Params), namedResultObjs(pass, fn.Type.Results), false, false)
	fc.scopes = append(fc.scopes, scope)
	fallsThrough := fc.walkBlock(fn.Body, state)
	exitState := fc.finishScope(scope, state, fallsThrough)
	fc.scopes = fc.scopes[:len(fc.scopes)-1]

	var returnEdges [][]helperEdge
	nSlots := max(len(scope.returnRefs), len(scope.returnLits))
	if nSlots > 0 {
		returnEdges = make([][]helperEdge, nSlots)
		for i := range nSlots {
			retEdgeSet := map[helperEdge]bool{}
			fc.activeEdges = retEdgeSet
			if i < len(scope.returnRefs) && scope.returnRefs[i] != nil {
				fc.emitHelperRef(scope.returnRefs[i], false, false)
			}
			if i < len(scope.returnLits) {
				for _, lit := range scope.returnLits[i] {
					if lit == nil {
						continue
					}
					retEdgeSet[helperEdge{retLit: lit}] = true
					fc.invokeClosure(lit, nil, exitState.clone(), false, false, nil)
				}
			}
			if len(retEdgeSet) > 0 {
				slot := make([]helperEdge, 0, len(retEdgeSet))
				for e := range retEdgeSet {
					slot = append(slot, e)
				}
				returnEdges[i] = slot
			}
		}
		fc.activeEdges = edgeSet
	}

	out := make([]helperEdge, 0, len(edgeSet))
	for e := range edgeSet {
		out = append(out, e)
	}
	return helperSummary{edges: out, returnEdges: returnEdges}
}

type argOrigin struct {
	wt         bool
	wd         bool
	ev         bool
	sev        bool
	lits       []*ast.FuncLit
	href       *helperRef
	testTarget types.Object
}

type deferredClosure struct {
	lits        []*ast.FuncLit
	href        *helperRef
	inBubble    bool
	inPolling   bool
	stack       []ast.Node
	conditional bool
	chain       []*ast.FuncLit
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
	lit         *ast.FuncLit
	stack       []ast.Node
	callState   *wallState
	inBubble    bool
	inPolling   bool
	conditional bool
}

type invScope struct {
	testObj             types.Object
	resultObjs          []types.Object
	isSubtest           bool
	conditional         bool
	parallelUncond      bool
	parallelSyncState   *wallState
	parallelPostState   *wallState
	parallelResumeState *wallState
	parallelSubtests    []parallelSubtest
	postWritten         map[types.Object]bool
	deferred            []deferredClosure
	cleanups            []deferredClosure
	returnState         *wallState
	hasReturn           bool
	returnRefs          []*helperRef
	returnLits          [][]*ast.FuncLit
	returnedLitSet      map[*ast.FuncLit]bool
	gotoStates          map[string]*wallState
	uncalledClosures    []uncalledClosure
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
				continue
			}
			objs = append(objs, pass.TypesInfo.Defs[name])
		}
	}
	return objs
}

func newInvScope(testObj types.Object, resultObjs []types.Object, isSubtest, conditional bool) *invScope {
	return &invScope{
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
	pass               *analysis.Pass
	fnBody             *ast.BlockStmt
	inBubble           func(ast.Node) bool
	origins            *funcOrigins
	reportedSQLConsts  map[*types.Const]bool
	reportedPos        map[token.Pos]bool
	hasEnvSkip         bool
	hasScaleEnvSkip    bool
	scaleEnvSkipPos    token.Pos
	hasTimedMeasure    bool
	reporting          bool
	simulating         bool
	inUncalled         bool
	draining           bool
	drainChain         []*ast.FuncLit
	simScopeFloor      int
	branchDepth        int
	bubbleDepth        int
	pollingDepth       int
	stack              []ast.Node
	targets            []*controlTarget
	scopes             []*invScope
	invokedClosures    map[*ast.FuncLit]bool
	activeClosures     map[*ast.FuncLit]bool
	uncalledQueued     map[*ast.FuncLit]bool
	exemptReturnedLits map[*ast.FuncLit]bool
	bubbleReturnedLits map[*ast.FuncLit]bool
	helpers            map[types.Object]*ast.FuncDecl
	helperReturns      map[types.Object][][]helperEdge
	activeEdges        map[helperEdge]bool
	callReturnRefs     map[*ast.CallExpr][]*helperRef
	callReturnLits     map[*ast.CallExpr][][]*ast.FuncLit
}

type testSignals struct {
	hasEnvSkip      bool
	scaleEnvSkipPos token.Pos
	hasTimedMeasure bool
}

func checkTestFunc(
	pass *analysis.Pass,
	fn *ast.FuncDecl,
	inBubble func(ast.Node) bool,
	exemptReturnedLits, bubbleReturnedLits map[*ast.FuncLit]bool,
) testSignals {
	fc := &funcChecker{
		pass:               pass,
		fnBody:             fn.Body,
		inBubble:           inBubble,
		origins:            collectFuncOrigins(pass, fn.Body),
		reportedSQLConsts:  map[*types.Const]bool{},
		reportedPos:        map[token.Pos]bool{},
		reporting:          true,
		invokedClosures:    map[*ast.FuncLit]bool{},
		activeClosures:     map[*ast.FuncLit]bool{},
		uncalledQueued:     map[*ast.FuncLit]bool{},
		exemptReturnedLits: exemptReturnedLits,
		bubbleReturnedLits: bubbleReturnedLits,
		callReturnLits:     map[*ast.CallExpr][][]*ast.FuncLit{},
	}
	state := newWallState()
	scope := newInvScope(testingParamObj(pass, fn.Type.Params), namedResultObjs(pass, fn.Type.Results), false, false)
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
	// Rule 3: env-gated or timed scale/perf/stress/soak/drill Test* functions.
	switch {
	case isScaleDrillName(fn.Name.Name) && sig.hasEnvSkip:
		pass.Reportf(fn.Name.Pos(), "%s looks like an env-gated scale or performance drill in a Test function; move it to func Benchmark*", fn.Name.Name)
	case sig.scaleEnvSkipPos.IsValid():
		pass.Reportf(sig.scaleEnvSkipPos, "%s skips on a scale/volume environment variable in a Test function; move it to func Benchmark*", fn.Name.Name)
	case isScaleDrillName(fn.Name.Name) && sig.hasTimedMeasure:
		pass.Reportf(fn.Name.Pos(), "%s measures wall-clock duration in a scale or performance Test function; move it to func Benchmark*", fn.Name.Name)
	}
}

func checkHelperFunc(
	pass *analysis.Pass,
	fn *ast.FuncDecl,
	inBubble func(ast.Node) bool,
	timingExempt bool,
	exemptReturnedLits, bubbleReturnedLits map[*ast.FuncLit]bool,
) testSignals {
	fc := &funcChecker{
		pass:               pass,
		fnBody:             fn.Body,
		inBubble:           inBubble,
		origins:            collectFuncOrigins(pass, fn.Body),
		reportedSQLConsts:  map[*types.Const]bool{},
		reportedPos:        map[token.Pos]bool{},
		reporting:          true,
		invokedClosures:    map[*ast.FuncLit]bool{},
		activeClosures:     map[*ast.FuncLit]bool{},
		uncalledQueued:     map[*ast.FuncLit]bool{},
		exemptReturnedLits: exemptReturnedLits,
		bubbleReturnedLits: bubbleReturnedLits,
		callReturnLits:     map[*ast.CallExpr][][]*ast.FuncLit{},
	}
	if timingExempt {
		fc.pollingDepth = 1
	}
	state := newWallState()
	scope := newInvScope(testingParamObj(pass, fn.Type.Params), namedResultObjs(pass, fn.Type.Results), false, false)
	fc.scopes = append(fc.scopes, scope)
	fallsThrough := fc.walkBlock(fn.Body, state)
	fc.finishScope(scope, state, fallsThrough)
	fc.scopes = fc.scopes[:len(fc.scopes)-1]

	if fc.hasScaleEnvSkip {
		pass.Reportf(fc.scaleEnvSkipPos, "%s skips on a scale/volume environment variable in a Test helper; move it to func Benchmark*", fn.Name.Name)
	}
	return testSignals{
		hasEnvSkip:      fc.hasEnvSkip,
		hasTimedMeasure: fc.hasTimedMeasure,
	}
}

func (fc *funcChecker) finishScope(scope *invScope, fallthroughState *wallState, fallsThrough bool) *wallState {
	exitState := newWallState()
	if fallsThrough {
		exitState.mergeFrom(fallthroughState)
	}
	if scope.hasReturn {
		exitState.mergeFrom(scope.returnState)
	}
	// Run deferred closures and then t.Cleanup callbacks in LIFO order.
	// Finite repeated registrations all run; recursive re-registrations made
	// while draining are bounded by the active drain chain.
	runQueued := func(queue *[]deferredClosure, st *wallState) {
		savedDraining := fc.draining
		savedChain := fc.drainChain
		fc.draining = true
		for len(*queue) > 0 {
			last := len(*queue) - 1
			d := (*queue)[last]
			*queue = (*queue)[:last]
			if d.href != nil {
				fc.emitHelperRef(d.href, d.inBubble || fc.bubbleDepth > 0, d.inPolling || fc.pollingDepth > 0)
			}
			pending := make([]*ast.FuncLit, 0, len(d.lits))
			hasReal := false
			for _, lit := range d.lits {
				if lit == nil {
					pending = append(pending, nil)
					continue
				}
				if slices.Contains(d.chain, lit) {
					continue
				}
				hasReal = true
				pending = append(pending, lit)
			}
			if !hasReal {
				continue
			}
			fc.drainChain = d.chain
			if d.inBubble {
				fc.bubbleDepth++
			}
			if d.inPolling {
				fc.pollingDepth++
			}
			if d.conditional {
				defState := st.clone()
				fc.branchDepth++
				fc.invokeClosureSet(pending, d.stack, defState, false, false, d.args)
				fc.branchDepth--
				st.mergeFrom(defState)
			} else {
				fc.invokeClosureSet(pending, d.stack, st, false, false, d.args)
			}
			if d.inPolling {
				fc.pollingDepth--
			}
			if d.inBubble {
				fc.bubbleDepth--
			}
		}
		fc.drainChain = savedChain
		fc.draining = savedDraining
	}
	runQueued(&scope.deferred, exitState)
	if len(scope.resultObjs) > 0 && scope.hasReturn && fc.callReturnLits != nil {
		namedRefs := make([]*helperRef, len(scope.resultObjs))
		namedLits := make([][]*ast.FuncLit, len(scope.resultObjs))
		for i, obj := range scope.resultObjs {
			if obj == nil {
				continue
			}
			if ref := exitState.helperRefs[obj]; !ref.empty() {
				namedRefs[i] = ref.clone()
			}
			for _, lit := range exitState.closures[obj] {
				if lit != nil && !slices.Contains(namedLits[i], lit) {
					namedLits[i] = append(namedLits[i], lit)
					scope.returnedLitSet[lit] = true
				}
			}
		}
		mergeReturnSlots(&scope.returnRefs, &scope.returnLits, namedRefs, namedLits)
	}
	if len(scope.parallelSubtests) > 0 {
		parentFinal := exitState.clone()
		savedDraining := fc.draining
		savedChain := fc.drainChain
		fc.draining = true
		for len(scope.parallelSubtests) > 0 {
			ps := scope.parallelSubtests[0]
			scope.parallelSubtests = scope.parallelSubtests[1:]
			if ps.lit == nil || ps.callState == nil || slices.Contains(savedChain, ps.lit) {
				continue
			}
			fc.drainChain = savedChain
			if ps.inBubble {
				fc.bubbleDepth++
			}
			if ps.inPolling {
				fc.pollingDepth++
			}
			resumeState := ps.callState.clone()
			if ps.conditional {
				fc.branchDepth++
				fc.invokeClosureWithResume(ps.lit, ps.stack, resumeState, true, true, nil, parentFinal)
				fc.branchDepth--
			} else {
				fc.invokeClosureWithResume(ps.lit, ps.stack, resumeState, true, true, nil, parentFinal)
			}
			if ps.inPolling {
				fc.pollingDepth--
			}
			if ps.inBubble {
				fc.bubbleDepth--
			}
		}
		fc.drainChain = savedChain
		fc.draining = savedDraining
	}
	if scope.parallelPostState != nil {
		exitState.mergeFrom(scope.parallelPostState)
	}
	runQueued(&scope.cleanups, exitState)

	// Drain uncalled closures defined inside this invocation against its own
	// exitState. Mark inUncalled so diagnostic-only traversal does not mutate
	// enclosing subtest suspension state.
	origExit := exitState.clone()
	savedUncalled := fc.inUncalled
	fc.inUncalled = true
	for len(scope.uncalledClosures) > 0 {
		u := scope.uncalledClosures[0]
		scope.uncalledClosures = scope.uncalledClosures[1:]
		if fc.invokedClosures[u.lit] {
			continue
		}
		if scope.returnedLitSet[u.lit] {
			if fc.helpers != nil {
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
		merged := u.defState.clone()
		merged.mergeFrom(origExit)
		savedPoll := fc.pollingDepth
		savedBubble := fc.inBubble
		if fc.exemptReturnedLits[u.lit] {
			fc.pollingDepth++
		}
		if fc.bubbleReturnedLits[u.lit] {
			fc.inBubble = func(ast.Node) bool { return true }
		}
		fc.invokeClosure(u.lit, u.stack, merged, false, false, nil)
		runQueued(&scope.cleanups, merged)
		fc.pollingDepth = savedPoll
		fc.inBubble = savedBubble
	}
	fc.inUncalled = savedUncalled
	if scope.parallelSyncState != nil {
		if scope.parallelUncond {
			// An unconditional t.Parallel() suspends the subtest until the
			// parent returns: return only the synchronous pre-suspension state
			// to the parent body and propagate post-suspension and descendant
			// parallel writes (with their final post-cleanup values) to the
			// parent test scope's cleanup phase.
			if len(scope.postWritten) > 0 || scope.parallelPostState != nil {
				for i := len(fc.scopes) - 2; i >= 0; i-- {
					if fc.scopes[i].testObj != nil || i == 0 {
						parent := fc.scopes[i]
						if parent.parallelPostState == nil {
							parent.parallelPostState = newWallState()
						}
						filtered := exitState.clone()
						filtered.retain(func(obj types.Object) bool {
							return scope.postWritten[obj] || scope.parallelPostState.hasObj(obj)
						})
						parent.parallelPostState.mergeFrom(filtered)
						break
					}
				}
			}
			return scope.parallelSyncState
		}
		return mergeBranches(scope.parallelSyncState, exitState)
	}
	return exitState
}

func (fc *funcChecker) reportf(pos token.Pos, format string, args ...any) {
	if !fc.reporting || fc.reportedPos[pos] {
		return
	}
	fc.reportedPos[pos] = true
	fc.pass.Reportf(pos, format, args...)
}

type wallState struct {
	wallTime     map[types.Object]bool
	wallDur      map[types.Object]bool
	envVars      map[types.Object]bool
	scaleEnvVars map[types.Object]bool
	// closures maps a local variable to the set of possible *ast.FuncLit values
	// it can hold at this program point (a nil entry denotes an unknown or
	// non-literal function value).
	closures map[types.Object][]*ast.FuncLit
	// helperRefs maps a local variable to package-local helper functions or
	// returned-function edges it can hold during helper-reachability analysis.
	helperRefs map[types.Object]*helperRef
	// testAliases maps a local *testing.T / testing.TB alias variable to the
	// canonical test parameter object it holds (nil denotes an unknown/conflicting alias).
	testAliases map[types.Object]types.Object
}

func newWallState() *wallState {
	return &wallState{
		wallTime:     map[types.Object]bool{},
		wallDur:      map[types.Object]bool{},
		envVars:      map[types.Object]bool{},
		scaleEnvVars: map[types.Object]bool{},
		closures:     map[types.Object][]*ast.FuncLit{},
		helperRefs:   map[types.Object]*helperRef{},
		testAliases:  map[types.Object]types.Object{},
	}
}

func (w *wallState) clone() *wallState {
	cl := make(map[types.Object][]*ast.FuncLit, len(w.closures))
	for k, v := range w.closures {
		cl[k] = slices.Clone(v)
	}
	hr := make(map[types.Object]*helperRef, len(w.helperRefs))
	for k, v := range w.helperRefs {
		if v != nil {
			hr[k] = v.clone()
		}
	}
	return &wallState{
		wallTime:     maps.Clone(w.wallTime),
		wallDur:      maps.Clone(w.wallDur),
		envVars:      maps.Clone(w.envVars),
		scaleEnvVars: maps.Clone(w.scaleEnvVars),
		closures:     cl,
		helperRefs:   hr,
		testAliases:  maps.Clone(w.testAliases),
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
	for obj := range other.envVars {
		if !w.envVars[obj] {
			w.envVars[obj] = true
			changed = true
		}
	}
	for obj := range other.scaleEnvVars {
		if !w.scaleEnvVars[obj] {
			w.scaleEnvVars[obj] = true
			changed = true
		}
	}
	for obj, lits := range other.closures {
		for _, lit := range lits {
			if !slices.Contains(w.closures[obj], lit) {
				w.closures[obj] = append(w.closures[obj], lit)
				changed = true
			}
		}
	}
	for obj, ref := range other.helperRefs {
		if ref == nil {
			continue
		}
		if cur := w.helperRefs[obj]; cur == nil {
			w.helperRefs[obj] = ref.clone()
			changed = true
		} else if cur.mergeFrom(ref) {
			changed = true
		}
	}
	for obj, target := range other.testAliases {
		cur, exists := w.testAliases[obj]
		if !exists {
			w.testAliases[obj] = target
			changed = true
		} else if cur != target && cur != nil {
			w.testAliases[obj] = nil
			changed = true
		}
	}
	return changed
}

func (w *wallState) hasObj(obj types.Object) bool {
	if w == nil {
		return false
	}
	if w.wallTime[obj] || w.wallDur[obj] || w.envVars[obj] || w.scaleEnvVars[obj] {
		return true
	}
	if _, ok := w.closures[obj]; ok {
		return true
	}
	if _, ok := w.helperRefs[obj]; ok {
		return true
	}
	_, ok := w.testAliases[obj]
	return ok
}

func (w *wallState) retain(keep func(types.Object) bool) {
	dropBool := func(obj types.Object, _ bool) bool { return !keep(obj) }
	maps.DeleteFunc(w.wallTime, dropBool)
	maps.DeleteFunc(w.wallDur, dropBool)
	maps.DeleteFunc(w.envVars, dropBool)
	maps.DeleteFunc(w.scaleEnvVars, dropBool)
	maps.DeleteFunc(w.closures, func(obj types.Object, _ []*ast.FuncLit) bool { return !keep(obj) })
	maps.DeleteFunc(w.helperRefs, func(obj types.Object, _ *helperRef) bool { return !keep(obj) })
	maps.DeleteFunc(w.testAliases, func(obj types.Object, _ types.Object) bool { return !keep(obj) })
}

// mergeBranchFrom joins other into w in place as a sibling branch. Any variable
// holding closure literal(s) on only one side gets a nil entry representing its
// unknown/non-literal value on the other side.
func (w *wallState) mergeBranchFrom(other *wallState) bool {
	changed := false
	for obj := range other.closures {
		if len(w.closures[obj]) == 0 {
			w.closures[obj] = []*ast.FuncLit{nil}
			changed = true
		}
	}
	for obj := range w.closures {
		if len(other.closures[obj]) == 0 && !slices.Contains(w.closures[obj], nil) {
			w.closures[obj] = append(w.closures[obj], nil)
			changed = true
		}
	}
	for obj, target := range w.testAliases {
		if target != nil {
			if otherTarget, exists := other.testAliases[obj]; !exists || otherTarget != target {
				w.testAliases[obj] = nil
				changed = true
			}
		}
	}
	if w.mergeFrom(other) {
		changed = true
	}
	return changed
}

// mergeBranches joins two sibling control-flow branches. Any variable that
// holds closure literal(s) on only one branch gets a nil entry representing
// its unknown/non-literal value on the other branch.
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
	w.wallTime = other.wallTime
	w.wallDur = other.wallDur
	w.envVars = other.envVars
	w.scaleEnvVars = other.scaleEnvVars
	w.closures = other.closures
	w.helperRefs = other.helperRefs
	w.testAliases = other.testAliases
}

func (fc *funcChecker) push(n ast.Node) {
	fc.stack = append(fc.stack, n)
}

func (fc *funcChecker) pop() {
	fc.stack = fc.stack[:len(fc.stack)-1]
}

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
		// A labeled statement targeted by a prior goto becomes reachable again.
		if !fallsThrough {
			if ls, ok := stmt.(*ast.LabeledStmt); ok && len(fc.scopes) > 0 {
				if gs := fc.scopes[len(fc.scopes)-1].gotoStates[ls.Label.Name]; gs != nil {
					fallsThrough = true
					state.setFrom(gs.clone())
					cur = state
				}
			}
		}
		if !fc.walkStmt(stmt, cur, "") {
			if fallsThrough {
				fallsThrough = false
				cur = newWallState()
			}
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
					if fc.callReturnLits != nil {
						fc.walkExprValue(val, state)
					} else {
						fc.walkExpr(val, state)
					}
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
			fc.walkAssignLHS(lhs, state)
		}
		captureRHS := fc.callReturnLits != nil && (s.Tok == token.ASSIGN || s.Tok == token.DEFINE)
		for _, rhs := range s.Rhs {
			if captureRHS {
				fc.walkExprValue(rhs, state)
			} else {
				fc.walkExpr(rhs, state)
			}
		}
		fc.applyAssign(s, state)
		fc.pop()
		return true

	case *ast.IfStmt:
		fc.push(s)
		fc.walkStmt(s.Init, state, "")
		if fc.reporting && fc.isEnvGatedSkip(s, state) {
			fc.hasEnvSkip = true
			if !fc.hasScaleEnvSkip && fc.exprUsesScaleEnv(s.Cond, state) {
				fc.hasScaleEnvSkip = true
				fc.scaleEnvSkipPos = s.Pos()
			}
		}
		fc.walkExpr(s.Cond, state)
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
			onContinue = func(st *wallState) {
				fc.walkStmt(s.Post, st, "")
			}
		}
		fallsThrough := fc.walkLoop(label, infinite, nonEmpty, singleIter, onContinue, func(st *wallState) bool {
			fc.walkExpr(s.Cond, st)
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
			if bound, ok := fc.origins.resolveInt64(s.X, curFunc); ok && bound >= largeLoopBound {
				if !isByteOrSizeLoop(fc.pass, s.X, bound, s.Body) {
					fc.reportf(s.Pos(), "range over %d in a Test function; use injectable small page/batch sizes in Test* or move to func Benchmark*", bound)
				}
			}
		}
		fc.walkExpr(s.X, state)
		nonEmpty, singleIter := rangeLoopCardinality(s.X, fc.origins, curFunc)
		if exitsFirst {
			singleIter = true
		}
		fallsThrough := fc.walkLoop(label, false, nonEmpty, singleIter, nil, func(st *wallState) bool {
			fc.clearIdent(s.Key, st)
			fc.clearIdent(s.Value, st)
			return fc.walkBlock(s.Body, st)
		}, state)
		fc.pop()
		return fallsThrough

	case *ast.SwitchStmt:
		fc.push(s)
		fc.walkStmt(s.Init, state, "")
		fc.walkExpr(s.Tag, state)
		falls := fc.walkCaseList(label, s.Body, state)
		fc.pop()
		return falls

	case *ast.TypeSwitchStmt:
		fc.push(s)
		fc.walkStmt(s.Init, state, "")
		fc.walkStmt(s.Assign, state, "")
		falls := fc.walkCaseList(label, s.Body, state)
		fc.pop()
		return falls

	case *ast.SelectStmt:
		fc.push(s)
		falls := fc.walkCommList(label, s.Body, state)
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
		fc.walkExpr(s.X, state)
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
		if fc.callReturnLits != nil && len(fc.scopes) > 0 {
			sc := fc.scopes[len(fc.scopes)-1]
			var resRefs []*helperRef
			var resLits [][]*ast.FuncLit
			forwardedTuple := false
			if len(s.Results) == 1 {
				if call, ok := ast.Unparen(s.Results[0]).(*ast.CallExpr); ok {
					if tv, ok := fc.pass.TypesInfo.Types[s.Results[0]]; ok && tv.Type != nil {
						if tup, isTup := tv.Type.(*types.Tuple); isTup && tup.Len() > 1 {
							fc.walkCallExpr(call, state, true)
							if fc.helpers != nil {
								resRefs = fc.callReturnRefs[call]
							}
							resLits = fc.callReturnLits[call]
							forwardedTuple = true
						}
					}
				}
			}
			if !forwardedTuple {
				for i, res := range s.Results {
					if isFuncTypeExpr(fc.pass, res) {
						fc.walkExprValue(res, state)
						if ref := fc.resolveHelperRef(res, state); !ref.empty() {
							for len(resRefs) <= i {
								resRefs = append(resRefs, nil)
							}
							resRefs[i] = ref
						}
						if lits := fc.resolveClosures(res, state); len(lits) > 0 {
							for len(resLits) <= i {
								resLits = append(resLits, nil)
							}
							resLits[i] = slices.Clone(lits)
						}
					} else {
						fc.walkExpr(res, state)
					}
				}
			}
			if len(sc.resultObjs) > 0 {
				if len(s.Results) > 0 {
					for i, obj := range sc.resultObjs {
						if obj == nil {
							continue
						}
						if i < len(resRefs) && !resRefs[i].empty() {
							state.helperRefs[obj] = resRefs[i].clone()
						} else {
							delete(state.helperRefs, obj)
						}
						if i < len(resLits) && len(resLits[i]) > 0 {
							state.closures[obj] = slices.Clone(resLits[i])
						} else if _, had := state.closures[obj]; had {
							state.closures[obj] = []*ast.FuncLit{nil}
						}
					}
				}
			} else {
				mergeReturnSlots(&sc.returnRefs, &sc.returnLits, resRefs, resLits)
				for _, lits := range resLits {
					for _, lit := range lits {
						if lit != nil {
							sc.returnedLitSet[lit] = true
						}
					}
				}
			}
		} else {
			for _, res := range s.Results {
				fc.walkExpr(res, state)
			}
		}
		fc.recordReturn(state)
		fc.pop()
		return false

	case *ast.SendStmt:
		fc.push(s)
		fc.walkExpr(s.Chan, state)
		fc.walkExpr(s.Value, state)
		fc.pop()
		return true

	case *ast.IncDecStmt:
		fc.push(s)
		fc.walkExpr(s.X, state)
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
			if lbl != "" && len(fc.scopes) > 0 {
				sc := fc.scopes[len(fc.scopes)-1]
				if sc.gotoStates[lbl] == nil {
					sc.gotoStates[lbl] = newWallState()
				}
				sc.gotoStates[lbl].mergeFrom(state)
			}
			return false
		case token.FALLTHROUGH:
			return true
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
		if loopOnly && !t.isLoop {
			continue
		}
		if label == "" || t.label == label {
			return t
		}
	}
	return nil
}

// walkLoop computes a statement-order fixed point for loop-carried wall-clock
// origins (skipping back-edge propagation when singleIter is true), checks the
// loop once, and merges entry state into outgoing state only when zero
// iterations are possible.
func (fc *funcChecker) walkLoop(label string, infinite, nonEmpty, singleIter bool, onContinue func(*wallState), runIter func(*wallState) bool, state *wallState) bool {
	iterate := func(st *wallState) (*controlTarget, bool) {
		ct := &controlTarget{
			label:         label,
			isLoop:        true,
			continueState: newWallState(),
			breakState:    newWallState(),
		}
		fc.targets = append(fc.targets, ct)
		iterFalls := runIter(st)
		fc.targets = fc.targets[:len(fc.targets)-1]
		if ct.hasContinue && onContinue != nil {
			onContinue(ct.continueState)
		}
		return ct, iterFalls
	}

	if !nonEmpty {
		fc.branchDepth++
		defer func() { fc.branchDepth-- }()
	}

	loopEntry := state.clone()
	if !singleIter {
		savedReporting := fc.reporting
		savedSimulating := fc.simulating
		savedFloor := fc.simScopeFloor
		fc.reporting = false
		fc.simulating = true
		fc.simScopeFloor = len(fc.scopes)
		for {
			iterState := loopEntry.clone()
			ct, iterFalls := iterate(iterState)
			changed := false
			if iterFalls && loopEntry.mergeBranchFrom(iterState) {
				changed = true
			}
			if ct.hasContinue && loopEntry.mergeBranchFrom(ct.continueState) {
				changed = true
			}
			if !changed {
				break
			}
		}
		fc.reporting = savedReporting
		fc.simulating = savedSimulating
		fc.simScopeFloor = savedFloor
	}

	checkedState := loopEntry.clone()
	ct, iterFalls := iterate(checkedState)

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

func (fc *funcChecker) enqueue(queue *[]deferredClosure, lits []*ast.FuncLit, href *helperRef, inBubble, inPolling, conditional bool, args []argOrigin) {
	*queue = append(*queue, deferredClosure{
		lits:        lits,
		href:        href.clone(),
		inBubble:    inBubble,
		inPolling:   inPolling,
		stack:       slices.Clone(fc.stack),
		conditional: conditional,
		chain:       slices.Clone(fc.drainChain),
		args:        args,
	})
	if !fc.simulating {
		for _, lit := range lits {
			if lit != nil {
				fc.invokedClosures[lit] = true
			}
		}
	}
}

func (fc *funcChecker) walkDeferredOrGoCall(call *ast.CallExpr, state *wallState, isDefer bool) {
	if call == nil {
		return
	}
	fc.push(call)
	checkMemProbe(fc.pass, call, fc.inBubble(call), fc.reportf)
	if !fc.inBubble(call) && !fc.inTestifyPollingCallback() {
		fc.checkTestifyDurationCompare(call, state)
	}
	// Evaluate call arguments left-to-right at the defer/go statement,
	// snapshotting each argument's origin before later arguments mutate state.
	isBubbleCall := astutil.IsPackageFunc(fc.pass, call, "testing/synctest", "Test", "Run")
	isPollingCall := astutil.IsTestifyFunc(fc.pass, call, astutil.TestifyPollingFuncs...)
	var lits []*ast.FuncLit
	var href *helperRef
	if fc.helpers != nil {
		fc.walkExprValue(call.Fun, state)
		lits = fc.resolveClosures(call.Fun, state)
		href = fc.resolveHelperRef(call.Fun, state)
	} else {
		lits = fc.resolveClosures(call.Fun, state)
		if len(lits) == 0 {
			fc.walkExpr(call.Fun, state)
		}
	}
	var argOrigins []argOrigin
	if fc.helpers != nil && (isBubbleCall || isPollingCall) {
		for _, arg := range call.Args {
			if isFuncTypeExpr(fc.pass, arg) {
				fc.walkExprValue(arg, state)
				argLits := fc.resolveClosures(arg, state)
				argRef := fc.resolveHelperRef(arg, state)
				if isDefer {
					if len(fc.scopes) > 0 && (!fc.simulating || len(fc.scopes) > fc.simScopeFloor) {
						sc := fc.scopes[len(fc.scopes)-1]
						fc.enqueue(&sc.deferred, argLits, argRef, fc.inBubbleContext(arg) || isBubbleCall, fc.pollingDepth > 0 || isPollingCall, fc.branchDepth > 0 || !isBubbleCall, nil)
					}
				} else {
					fc.emitHelperRef(argRef, fc.inBubbleContext(arg) || isBubbleCall, fc.pollingDepth > 0 || isPollingCall)
					if len(argLits) > 0 {
						asyncState := state.clone()
						if isBubbleCall {
							fc.bubbleDepth++
						}
						if isPollingCall {
							fc.pollingDepth++
						}
						fc.invokeClosureSet(argLits, fc.stack, asyncState, false, false, nil)
						if isPollingCall {
							fc.pollingDepth--
						}
						if isBubbleCall {
							fc.bubbleDepth--
						}
						state.mergeFrom(asyncState)
					}
				}
				continue
			}
			fc.walkExpr(arg, state)
		}
	} else {
		argOrigins = fc.walkAndCaptureArgs(call.Args, state, len(lits) > 0)
	}
	if len(lits) > 0 || !href.empty() {
		if isDefer {
			// Do not register defers from fixed-point loop simulation passes onto
			// an outer invocation's committed defer stack.
			if len(fc.scopes) > 0 && (!fc.simulating || len(fc.scopes) > fc.simScopeFloor) {
				sc := fc.scopes[len(fc.scopes)-1]
				fc.enqueue(&sc.deferred, lits, href, fc.inBubbleContext(call), fc.pollingDepth > 0, fc.branchDepth > 0, argOrigins)
			}
		} else {
			// A goroutine runs asynchronously: union any wall-clock origins it can
			// write to captured variables without letting async overwrites clear
			// existing origins in the caller.
			fc.emitHelperRef(href, fc.inBubbleContext(call), fc.pollingDepth > 0)
			if len(lits) > 0 {
				asyncState := state.clone()
				fc.invokeClosureSet(lits, fc.stack, asyncState, false, false, argOrigins)
				state.mergeFrom(asyncState)
			}
		}
	}
	fc.pop()
}

func (fc *funcChecker) walkCaseList(label string, body *ast.BlockStmt, state *wallState) bool {
	if body == nil {
		return true
	}
	fc.push(body)
	ct := &controlTarget{
		label:      label,
		breakState: newWallState(),
	}
	fc.targets = append(fc.targets, ct)
	fc.branchDepth++

	var merged *wallState
	hasDefault := false
	var carryFallthrough *wallState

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
		if carryFallthrough != nil {
			branch = mergeBranches(branch, carryFallthrough)
			carryFallthrough = nil
		}
		bodyStmts := cc.Body
		hasFallthrough := false
		if n := len(bodyStmts); n > 0 {
			if br, ok := bodyStmts[n-1].(*ast.BranchStmt); ok && br.Tok == token.FALLTHROUGH {
				hasFallthrough = true
				bodyStmts = bodyStmts[:n-1]
			}
		}
		branchFalls := fc.walkStmtList(bodyStmts, branch)
		if hasFallthrough && branchFalls {
			carryFallthrough = branch
		} else if branchFalls {
			merged = joinState(merged, branch)
		}
		fc.pop()
	}

	fc.branchDepth--
	fc.targets = fc.targets[:len(fc.targets)-1]
	if !hasDefault {
		merged = joinState(merged, state)
	}
	if ct.hasBreak {
		merged = joinState(merged, ct.breakState)
	}
	if merged != nil {
		state.setFrom(merged)
	}
	fc.pop()
	return merged != nil
}

func (fc *funcChecker) walkCommList(label string, body *ast.BlockStmt, state *wallState) bool {
	if body == nil {
		return true
	}
	fc.push(body)
	ct := &controlTarget{
		label:      label,
		breakState: newWallState(),
	}
	fc.targets = append(fc.targets, ct)
	fc.branchDepth++

	var merged *wallState
	for _, stmt := range body.List {
		cc, ok := stmt.(*ast.CommClause)
		if !ok {
			continue
		}
		fc.push(cc)
		branch := state.clone()
		fc.walkStmt(cc.Comm, branch, "")
		if fc.walkStmtList(cc.Body, branch) {
			merged = joinState(merged, branch)
		}
		fc.pop()
	}

	fc.branchDepth--
	fc.targets = fc.targets[:len(fc.targets)-1]
	if ct.hasBreak {
		merged = joinState(merged, ct.breakState)
	}
	if len(body.List) == 0 {
		fc.pop()
		return false
	}
	if merged != nil {
		state.setFrom(merged)
	}
	fc.pop()
	return merged != nil
}

func (fc *funcChecker) walkAssignLHS(lhs ast.Expr, state *wallState) {
	if _, ok := ast.Unparen(lhs).(*ast.Ident); ok {
		return
	}
	fc.walkExpr(lhs, state)
}

func (fc *funcChecker) inBubbleContext(n ast.Node) bool {
	return fc.bubbleDepth > 0 || (n != nil && fc.inBubble(n))
}

func (fc *funcChecker) emitHelperRef(ref *helperRef, inBubble, inPolling bool) {
	if ref == nil || ref.empty() || fc.helpers == nil || fc.simulating {
		return
	}
	for h := range ref.helpers {
		fc.activeEdges[helperEdge{target: h, inBubble: inBubble, inPolling: inPolling}] = true
	}
	for _, re := range ref.retEdges {
		fc.activeEdges[helperEdge{
			target:    re.target,
			retLit:    re.retLit,
			inBubble:  re.inBubble || inBubble,
			inPolling: re.inPolling || inPolling,
		}] = true
	}
}

func (fc *funcChecker) resolveHelperRef(e ast.Expr, state *wallState) *helperRef {
	if fc.helpers == nil || e == nil {
		return nil
	}
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		obj := fc.pass.TypesInfo.Uses[x]
		if obj == nil {
			return nil
		}
		if fc.helpers[obj] != nil {
			return &helperRef{helpers: map[types.Object]bool{obj: true}}
		}
		return state.helperRefs[obj].clone()
	case *ast.SelectorExpr:
		if obj := fc.pass.TypesInfo.Uses[x.Sel]; obj != nil && fc.helpers[obj] != nil {
			return &helperRef{helpers: map[types.Object]bool{obj: true}}
		}
	case *ast.IndexExpr:
		if isFuncTypeExpr(fc.pass, x) {
			return fc.resolveHelperRef(x.X, state)
		}
	case *ast.IndexListExpr:
		if isFuncTypeExpr(fc.pass, x) {
			return fc.resolveHelperRef(x.X, state)
		}
	case *ast.CallExpr:
		if refs := fc.callReturnRefs[x]; len(refs) > 0 && refs[0] != nil {
			return refs[0].clone()
		}
	}
	return nil
}

func (fc *funcChecker) resolveClosures(e ast.Expr, state *wallState) []*ast.FuncLit {
	switch x := ast.Unparen(e).(type) {
	case *ast.FuncLit:
		return []*ast.FuncLit{x}
	case *ast.Ident:
		if obj := fc.pass.TypesInfo.ObjectOf(x); obj != nil {
			if lits := state.closures[obj]; len(lits) > 0 {
				return lits
			}
		}
	case *ast.CallExpr:
		if fc.callReturnLits != nil {
			if lits := fc.callReturnLits[x]; len(lits) > 0 && len(lits[0]) > 0 {
				return lits[0]
			}
		}
	}
	return nil
}

func (fc *funcChecker) invokeClosureSet(lits []*ast.FuncLit, callStack []ast.Node, state *wallState, ownTestScope, isSubtest bool, callArgs []argOrigin) ([]*helperRef, [][]*ast.FuncLit) {
	if len(lits) == 0 {
		return nil, nil
	}
	// Initialize merged directly from lits[0] so nilaway proves merged is non-nil.
	merged := state.clone()
	retRefs, retLits := fc.invokeClosure(lits[0], callStack, merged, ownTestScope, isSubtest, callArgs)
	for _, lit := range lits[1:] {
		branch := state.clone()
		brRefs, brLits := fc.invokeClosure(lit, callStack, branch, ownTestScope, isSubtest, callArgs)
		mergeReturnSlots(&retRefs, &retLits, brRefs, brLits)
		merged = mergeBranches(merged, branch)
	}
	state.setFrom(merged)
	return retRefs, retLits
}

func (fc *funcChecker) invokeClosure(lit *ast.FuncLit, callStack []ast.Node, state *wallState, ownTestScope, isSubtest bool, callArgs []argOrigin) ([]*helperRef, [][]*ast.FuncLit) {
	return fc.invokeClosureWithResume(lit, callStack, state, ownTestScope, isSubtest, callArgs, nil)
}

func (fc *funcChecker) invokeClosureWithResume(lit *ast.FuncLit, callStack []ast.Node, state *wallState, ownTestScope, isSubtest bool, callArgs []argOrigin, parallelResume *wallState) ([]*helperRef, [][]*ast.FuncLit) {
	if lit == nil || fc.activeClosures[lit] {
		return nil, nil
	}
	fc.activeClosures[lit] = true
	if !fc.simulating {
		fc.invokedClosures[lit] = true
	}
	callerCond := fc.branchDepth > 0 || (len(fc.scopes) > 0 && fc.scopes[len(fc.scopes)-1].conditional)
	var subCallSnap *wallState
	if isSubtest && parallelResume == nil && !fc.simulating && !fc.inUncalled {
		subCallSnap = state.clone()
	}
	savedStack := fc.stack
	savedTargets := fc.targets
	savedBranchDepth := fc.branchDepth
	fc.stack = append(slices.Clone(callStack), lit)
	fc.targets = nil
	fc.branchDepth = 0

	var testObj types.Object
	if ownTestScope {
		testObj = testingParamObj(fc.pass, lit.Type.Params)
	}
	scope := newInvScope(testObj, namedResultObjs(fc.pass, lit.Type.Results), isSubtest, callerCond)
	scope.parallelResumeState = parallelResume
	fc.scopes = append(fc.scopes, scope)
	litState := state.clone()
	if ownTestScope && testObj != nil {
		delete(litState.testAliases, testObj)
	}
	if !ownTestScope && len(callArgs) > 0 {
		fc.bindCallParams(lit.Type.Params, callArgs, litState)
	}
	if fc.draining {
		fc.drainChain = append(fc.drainChain, lit)
	}
	fallsThrough := fc.walkBlock(lit.Body, litState)
	exitState := fc.finishScope(scope, litState, fallsThrough)
	if isSubtest && scope.parallelSyncState != nil && subCallSnap != nil {
		for i := len(fc.scopes) - 2; i >= 0; i-- {
			if fc.scopes[i].testObj != nil || i == 0 {
				fc.scopes[i].parallelSubtests = append(fc.scopes[i].parallelSubtests, parallelSubtest{
					lit:         lit,
					stack:       slices.Clone(callStack),
					callState:   subCallSnap,
					inBubble:    fc.inBubbleContext(lit),
					inPolling:   fc.pollingDepth > 0,
					conditional: callerCond,
				})
				break
			}
		}
	}
	if fc.draining {
		fc.drainChain = fc.drainChain[:len(fc.drainChain)-1]
	}
	fc.scopes = fc.scopes[:len(fc.scopes)-1]

	fc.branchDepth = savedBranchDepth
	fc.targets = savedTargets
	fc.stack = savedStack
	delete(fc.activeClosures, lit)
	state.setFrom(exitState)
	return scope.returnRefs, scope.returnLits
}

func (fc *funcChecker) bindCallParams(params *ast.FieldList, args []argOrigin, calleeState *wallState) {
	objs := make([]types.Object, 0, len(args))
	for _, field := range params.List {
		n := max(len(field.Names), 1)
		for i := range n {
			var obj types.Object
			if i < len(field.Names) && field.Names[i].Name != "_" {
				obj = fc.pass.TypesInfo.Defs[field.Names[i]]
			}
			objs = append(objs, obj)
		}
	}
	fc.applyArgOrigins(objs, args, calleeState)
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
	if fc.branchDepth > 0 || fc.inUncalled {
		return true
	}
	for i := targetIdx + 1; i < len(fc.scopes); i++ {
		if fc.scopes[i].conditional {
			return true
		}
	}
	return false
}

func (fc *funcChecker) hasReturnFrom(targetIdx int) bool {
	for i := targetIdx; i < len(fc.scopes); i++ {
		if fc.scopes[i].hasReturn {
			return true
		}
	}
	return false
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
	// When cleanup receiver ownership cannot be resolved (for example, an
	// unknown helper return or conflicting alias), attach to the outermost
	// test scope rather than silently shortening its lifetime to a subtest.
	if len(fc.scopes) > 0 {
		return fc.scopes[0], 0, false
	}
	return nil, -1, false
}

// walkExprValue evaluates expr without eagerly emitting helper edges for a
// returned or referenced function value, so assignments, returns, and callback
// registrations can carry the function value into its actual call context.
func (fc *funcChecker) walkExprValue(expr ast.Expr, state *wallState) {
	if expr == nil {
		return
	}
	switch u := ast.Unparen(expr).(type) {
	case *ast.Ident:
		if fc.helpers != nil && isFuncTypeExpr(fc.pass, expr) {
			return
		}
	case *ast.SelectorExpr:
		if fc.helpers != nil && isFuncTypeExpr(fc.pass, expr) {
			if obj := fc.pass.TypesInfo.Uses[u.Sel]; obj != nil && fc.helpers[obj] != nil {
				return
			}
		}
	case *ast.IndexExpr:
		if fc.helpers != nil && isFuncTypeExpr(fc.pass, expr) {
			fc.walkExprValue(u.X, state)
			return
		}
	case *ast.IndexListExpr:
		if fc.helpers != nil && isFuncTypeExpr(fc.pass, expr) {
			fc.walkExprValue(u.X, state)
			return
		}
	case *ast.CallExpr:
		fc.push(u)
		fc.walkCallExpr(u, state, true)
		fc.pop()
		return
	}
	fc.walkExpr(expr, state)
}

func (fc *funcChecker) walkCallExpr(e *ast.CallExpr, state *wallState, captureReturn bool) {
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
	isPollingCallbackCall := astutil.IsTestifyFunc(fc.pass, e, astutil.TestifyPollingFuncs...)

	if !fc.inUncalled && isTestingMethod(fc.pass, e, "Parallel") {
		if recv, _ := testingCallReceiver(fc.pass, e); recv != nil {
			if sc, scIdx, _ := fc.findTestScope(recv, state, true); sc != nil {
				sc.parallelSyncState = joinState(sc.parallelSyncState, state)
				if !fc.isConditionalTo(scIdx) && !fc.hasReturnFrom(scIdx) {
					sc.parallelUncond = true
				}
				if sc.parallelResumeState != nil {
					state.mergeFrom(sc.parallelResumeState)
				}
			}
		}
	}

	var retRefs []*helperRef
	var retLits [][]*ast.FuncLit
	if funLit, ok := ast.Unparen(e.Fun).(*ast.FuncLit); ok {
		argOrigins := fc.walkAndCaptureArgs(e.Args, state, true)
		retRefs, retLits = fc.invokeClosure(funLit, fc.stack, state, false, false, argOrigins)
	} else {
		var funRef *helperRef
		if fc.callReturnLits != nil {
			fc.walkExprValue(e.Fun, state)
			funRef = fc.resolveHelperRef(e.Fun, state)
		} else {
			fc.walkExpr(e.Fun, state)
		}
		calledLits := fc.resolveClosures(e.Fun, state)
		var cleanupRecv ast.Expr
		var cleanupArgIdx int
		if isCleanupCall {
			cleanupRecv, cleanupArgIdx = testingCallReceiver(fc.pass, e)
		}
		var argOrigins []argOrigin
		if len(calledLits) > 0 {
			argOrigins = make([]argOrigin, len(e.Args))
		}
		for argIdx, arg := range e.Args {
			if isBubbleCall || isSubtestCall || (isCleanupCall && argIdx == cleanupArgIdx) || isPollingCallbackCall {
				if fc.callReturnLits != nil && isFuncTypeExpr(fc.pass, arg) {
					fc.walkExprValue(arg, state)
				}
				argLits := fc.resolveClosures(arg, state)
				argRef := fc.resolveHelperRef(arg, state)
				if len(argLits) > 0 || !argRef.empty() {
					switch {
					case isPollingCallbackCall:
						fc.pollingDepth++
						fc.emitHelperRef(argRef, fc.inBubbleContext(arg), true)
						if len(argLits) > 0 {
							pollState := state.clone()
							fc.invokeClosureSet(argLits, fc.stack, pollState, false, false, nil)
							state.mergeFrom(pollState)
						}
						fc.pollingDepth--
					case isCleanupCall:
						if cleanupRecv != nil {
							targetScope, targetIdx, resolved := fc.findTestScope(cleanupRecv, state, false)
							if targetScope != nil {
								if !fc.simulating || targetIdx >= fc.simScopeFloor {
									fc.enqueue(&targetScope.cleanups, argLits, argRef, fc.inBubbleContext(arg), fc.pollingDepth > 0, fc.isConditionalTo(targetIdx) || !resolved, nil)
								}
								continue
							}
						}
						// Unresolved cleanup receiver: still walk the callback so
						// diagnostics inside it are reported.
						fc.emitHelperRef(argRef, fc.inBubbleContext(arg), fc.pollingDepth > 0)
						fc.walkExpr(arg, state)
					default:
						if isBubbleCall {
							fc.bubbleDepth++
						}
						fc.emitHelperRef(argRef, fc.inBubbleContext(arg) || isBubbleCall, fc.pollingDepth > 0)
						if len(argLits) > 0 {
							fc.invokeClosureSet(argLits, fc.stack, state, isSubtestCall || isBubbleCall, isSubtestCall, nil)
						}
						if isBubbleCall {
							fc.bubbleDepth--
						}
					}
					continue
				}
				if fc.callReturnLits != nil && isFuncTypeExpr(fc.pass, arg) {
					continue
				}
			}
			if fc.callReturnLits != nil && len(calledLits) > 0 && isFuncTypeExpr(fc.pass, arg) {
				fc.walkExprValue(arg, state)
			} else {
				fc.walkExpr(arg, state)
			}
			if argOrigins != nil {
				argOrigins[argIdx] = fc.captureArgOrigin(arg, state)
			}
		}
		if funRef != nil && !funRef.empty() {
			callInBubble := fc.inBubbleContext(e)
			fc.emitHelperRef(funRef, callInBubble, fc.pollingDepth > 0)
			for h := range funRef.helpers {
				for i, edges := range fc.helperReturns[h] {
					if len(edges) > 0 {
						slot := make([]*helperRef, i+1)
						slot[i] = &helperRef{retEdges: slices.Clone(edges)}
						mergeReturnSlots(&retRefs, &retLits, slot, nil)
					}
				}
			}
		}
		if len(calledLits) > 0 {
			litRefs, litLits := fc.invokeClosureSet(calledLits, fc.stack, state, false, false, argOrigins)
			mergeReturnSlots(&retRefs, &retLits, litRefs, litLits)
		}
	}
	if fc.callReturnLits != nil {
		if captureReturn {
			if fc.helpers != nil {
				fc.callReturnRefs[e] = retRefs
			}
			fc.callReturnLits[e] = retLits
		} else {
			if fc.helpers != nil {
				callInBubble := fc.inBubbleContext(e)
				for _, ref := range retRefs {
					fc.emitHelperRef(ref, callInBubble, fc.pollingDepth > 0)
				}
			}
			for _, lits := range retLits {
				if len(lits) > 0 {
					fc.invokeClosureSet(lits, fc.stack, state, false, false, nil)
				}
			}
		}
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
		fc.walkCallExpr(e, state, false)

	case *ast.Ident:
		if fc.helpers != nil {
			fc.emitHelperRef(fc.resolveHelperRef(e, state), fc.inBubbleContext(e), fc.pollingDepth > 0)
		}

	case *ast.BinaryExpr:
		if !fc.inBubbleContext(e) && isOrderOp(e.Op) && (fc.isWallDur(e.X, state) || fc.isWallDur(e.Y, state)) {
			if !fc.inPollingLoopExpr() {
				fc.reportf(e.Pos(), "wall-clock duration comparison in Test function makes the test timing-dependent; move timing measurements to func Benchmark* or run under testing/synctest")
			}
		}
		fc.walkExpr(e.X, state)
		if e.Op == token.LAND || e.Op == token.LOR {
			rhsState := state.clone()
			fc.branchDepth++
			fc.walkExpr(e.Y, rhsState)
			fc.branchDepth--
			state.setFrom(mergeBranches(state, rhsState))
		} else {
			fc.walkExpr(e.Y, state)
		}

	case *ast.FuncLit:
		// Non-immediately-invoked closure literal (assigned to a variable or
		// passed to a helper). Queue it on the defining invocation scope so it
		// is checked against that scope's exit state if never directly invoked.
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
		fc.walkExpr(e.X, state)
	case *ast.UnaryExpr:
		fc.walkExpr(e.X, state)
	case *ast.StarExpr:
		fc.walkExpr(e.X, state)
	case *ast.SelectorExpr:
		if fc.helpers != nil {
			if ref := fc.resolveHelperRef(e, state); !ref.empty() {
				fc.emitHelperRef(ref, fc.inBubbleContext(e), fc.pollingDepth > 0)
				break
			}
		}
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
				n := typ.Len()
				return n > 0, n == 1
			case *types.Slice:
				if len(cl.Elts) == 0 {
					return false, false
				}
				for _, elt := range cl.Elts {
					if _, keyed := elt.(*ast.KeyValueExpr); keyed {
						return true, false
					}
				}
				return true, len(cl.Elts) == 1
			case *types.Map:
				return len(cl.Elts) > 0, len(cl.Elts) == 1
			}
		}
		return len(cl.Elts) > 0, false
	}
	if tv, ok := origins.pass.TypesInfo.Types[expr]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
		n := utf8.RuneCountInString(constant.StringVal(tv.Value))
		return n > 0, n == 1
	}
	return false, false
}

func (fc *funcChecker) applyValueSpec(vs *ast.ValueSpec, state *wallState) {
	if len(vs.Values) == 0 {
		for _, id := range vs.Names {
			fc.clearIdent(id, state)
		}
		return
	}
	objs := make([]types.Object, len(vs.Names))
	for i, id := range vs.Names {
		if id.Name != "_" {
			objs[i] = fc.pass.TypesInfo.Defs[id]
		}
	}
	if len(vs.Values) == 1 && len(vs.Names) > 1 {
		fc.applyMultiReturn(objs, vs.Values[0], state)
		return
	}
	if len(vs.Names) != len(vs.Values) {
		return
	}
	fc.applyParallel(objs, vs.Values, state)
}

func (fc *funcChecker) applyMultiReturn(objs []types.Object, rhs ast.Expr, state *wallState) {
	wt := fc.isWallTime(rhs, state)
	wd := fc.isWallDur(rhs, state)
	ev := fc.exprUsesEnv(rhs, state)
	sev := fc.exprUsesScaleEnv(rhs, state)
	var retRefs []*helperRef
	var retLits [][]*ast.FuncLit
	if fc.callReturnLits != nil {
		if call, ok := ast.Unparen(rhs).(*ast.CallExpr); ok {
			if fc.helpers != nil {
				retRefs = fc.callReturnRefs[call]
			}
			retLits = fc.callReturnLits[call]
		}
	}
	for i, obj := range objs {
		if obj == nil {
			if i < len(retRefs) && retRefs[i] != nil {
				fc.emitHelperRef(retRefs[i], fc.inBubbleContext(rhs), fc.pollingDepth > 0)
			}
			if i < len(retLits) && len(retLits[i]) > 0 {
				fc.invokeClosureSet(retLits[i], fc.stack, state, false, false, nil)
			}
			continue
		}
		if i < len(retLits) && len(retLits[i]) > 0 {
			state.closures[obj] = slices.Clone(retLits[i])
		} else if _, had := state.closures[obj]; had {
			state.closures[obj] = []*ast.FuncLit{nil}
		}
		if i < len(retRefs) && !retRefs[i].empty() {
			state.helperRefs[obj] = retRefs[i].clone()
		} else {
			delete(state.helperRefs, obj)
		}
		if isTestingType(obj.Type(), "T", "TB") {
			state.testAliases[obj] = nil
		}
		setWallOrigin(state, obj, wt, wd, ev, sev)
		fc.markPostWritten(obj)
	}
}

func (fc *funcChecker) applyAssign(s *ast.AssignStmt, state *wallState) {
	if s.Tok != token.ASSIGN && s.Tok != token.DEFINE {
		// Compound assignments like `d += time.Second` preserve existing wallDur
		// or taint LHS if RHS is wallDur/env.
		if len(s.Lhs) == 1 && len(s.Rhs) == 1 {
			if obj := fc.identObj(s.Lhs[0]); obj != nil {
				if fc.isWallDur(s.Rhs[0], state) {
					state.wallDur[obj] = true
				}
				if fc.exprUsesEnv(s.Rhs[0], state) {
					state.envVars[obj] = true
				}
				if fc.exprUsesScaleEnv(s.Rhs[0], state) {
					state.scaleEnvVars[obj] = true
				}
				fc.markPostWritten(obj)
			}
		}
		return
	}
	if len(s.Rhs) == 1 && len(s.Lhs) > 1 {
		objs := make([]types.Object, len(s.Lhs))
		for i, lhs := range s.Lhs {
			objs[i] = fc.identObj(lhs)
		}
		fc.applyMultiReturn(objs, s.Rhs[0], state)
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

func (fc *funcChecker) captureArgOrigin(arg ast.Expr, state *wallState) argOrigin {
	return argOrigin{
		wt:         fc.isWallTime(arg, state),
		wd:         fc.isWallDur(arg, state),
		ev:         fc.exprUsesEnv(arg, state),
		sev:        fc.exprUsesScaleEnv(arg, state),
		lits:       slices.Clone(fc.resolveClosures(arg, state)),
		href:       fc.resolveHelperRef(arg, state),
		testTarget: fc.resolveTestObj(arg, state),
	}
}

func (fc *funcChecker) walkAndCaptureArgs(args []ast.Expr, state *wallState, deferFuncArgs bool) []argOrigin {
	origins := make([]argOrigin, len(args))
	for i, arg := range args {
		if fc.helpers != nil && deferFuncArgs && isFuncTypeExpr(fc.pass, arg) {
			fc.walkExprValue(arg, state)
		} else {
			fc.walkExpr(arg, state)
		}
		origins[i] = fc.captureArgOrigin(arg, state)
	}
	return origins
}

func (fc *funcChecker) captureArgOrigins(args []ast.Expr, state *wallState) []argOrigin {
	origins := make([]argOrigin, len(args))
	for i, arg := range args {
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
		if len(orig.lits) == 0 {
			if _, had := state.closures[obj]; had {
				state.closures[obj] = []*ast.FuncLit{nil}
			}
		} else {
			state.closures[obj] = slices.Clone(orig.lits)
		}
		if !orig.href.empty() {
			state.helperRefs[obj] = orig.href.clone()
		} else {
			delete(state.helperRefs, obj)
		}
		if isTestingType(obj.Type(), "T", "TB") {
			state.testAliases[obj] = orig.testTarget
		}
		setWallOrigin(state, obj, orig.wt, orig.wd, orig.ev, orig.sev)
	}
}

func (fc *funcChecker) applyParallel(objs []types.Object, rhs []ast.Expr, state *wallState) {
	fc.applyArgOrigins(objs, fc.captureArgOrigins(rhs, state), state)
	for _, obj := range objs {
		if obj != nil {
			fc.markPostWritten(obj)
		}
	}
}

func setWallOrigin(state *wallState, obj types.Object, wt, wd, ev, sev bool) {
	if ev {
		state.envVars[obj] = true
	} else {
		delete(state.envVars, obj)
	}
	if sev {
		state.scaleEnvVars[obj] = true
	} else {
		delete(state.scaleEnvVars, obj)
	}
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
		delete(state.envVars, obj)
		delete(state.scaleEnvVars, obj)
		if _, had := state.closures[obj]; had {
			state.closures[obj] = []*ast.FuncLit{nil}
		}
		delete(state.helperRefs, obj)
		if isTestingType(obj.Type(), "T", "TB") {
			state.testAliases[obj] = nil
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
		isCtrl       bool
		isFunc       bool
		savedCtrlDep int
	}
	var frames []frame
	var funcStack []*ast.FuncLit
	var controlDepth int
	curOwner := func() *ast.FuncLit {
		if len(funcStack) == 0 {
			return nil
		}
		return funcStack[len(funcStack)-1]
	}
	recordTargetWrite := func(expr ast.Expr, node ast.Node) {
		if expr == nil {
			return
		}
		if id, ok := ast.Unparen(expr).(*ast.Ident); ok && id.Name != "_" {
			if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
				o.writes[obj] = append(o.writes[obj], intWrite{
					node:      node,
					ownerFunc: curOwner(),
					inControl: controlDepth > 0,
				})
			}
		}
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
			recordTargetWrite(node.Key, node)
			recordTargetWrite(node.Value, node)
		case *ast.AssignStmt:
			if node.Tok != token.ASSIGN && node.Tok != token.DEFINE {
				for _, lhs := range node.Lhs {
					recordTargetWrite(lhs, node)
				}
				return true
			}
			if len(node.Rhs) == 1 && len(node.Lhs) > 1 {
				for _, lhs := range node.Lhs {
					recordTargetWrite(lhs, node)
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
						v, isConst := constantInt64(pass, node.Rhs[i])
						isDecl := node.Tok == token.DEFINE && pass.TypesInfo.Defs[id] != nil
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
						o.declFunc[obj] = curOwner()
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
						v, isConst := constantInt64(pass, node.Values[i])
						o.declFunc[obj] = curOwner()
						o.writes[obj] = append(o.writes[obj], intWrite{
							node:        node,
							ownerFunc:   curOwner(),
							isConstInit: isConst,
							isDecl:      true,
							val:         v,
							inControl:   controlDepth > 0,
						})
					}
				}
			}
		case *ast.IncDecStmt:
			recordTargetWrite(node.X, node)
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
		(w.ownerFunc == curFunc || w.ownerFunc == nil) &&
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

func (fc *funcChecker) exprUsesEnv(expr ast.Expr, state *wallState) bool {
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
			if astutil.IsPackageFunc(fc.pass, node, "os", "Getenv", "LookupEnv") {
				if name, ok := constantString(fc.pass, astutil.ArgAt(node, 0)); ok && isServiceConfigEnvVarName(name) && !isScaleEnvVarName(name) {
					return false
				}
				found = true
				return false
			}
		case *ast.Ident:
			if obj := fc.pass.TypesInfo.ObjectOf(node); obj != nil && state.envVars[obj] {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func (fc *funcChecker) isEnvGatedSkip(stmt *ast.IfStmt, state *wallState) bool {
	if !fc.exprUsesEnv(stmt.Cond, state) {
		return false
	}
	elseBlk, _ := stmt.Else.(*ast.BlockStmt)
	return blockHasSkip(fc.pass, stmt.Body) || blockHasSkip(fc.pass, elseBlk)
}

func (fc *funcChecker) exprUsesScaleEnv(expr ast.Expr, state *wallState) bool {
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
			if astutil.IsPackageFunc(fc.pass, node, "os", "Getenv", "LookupEnv") {
				if name, ok := constantString(fc.pass, astutil.ArgAt(node, 0)); ok && isScaleEnvVarName(name) {
					found = true
					return false
				}
			}
		case *ast.Ident:
			if obj := fc.pass.TypesInfo.ObjectOf(node); obj != nil && state.scaleEnvVars[obj] {
				found = true
				return false
			}
		}
		return true
	})
	return found
}

func constantString(pass *analysis.Pass, expr ast.Expr) (string, bool) {
	if expr == nil {
		return "", false
	}
	tv, ok := pass.TypesInfo.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

func isScaleEnvVarName(name string) bool {
	trimmed := strings.TrimPrefix(strings.ToUpper(name), "KENN_BENCH_")
	for _, w := range splitWords(trimmed) {
		switch w {
		case "volume", "gigabyte", "scale", "scales", "scaling",
			"stress", "stresses", "stressing",
			"perf", "performance",
			"soak", "soaks", "soaking",
			"drill", "drills",
			"heavy", "million":
			return true
		}
	}
	return false
}

// isServiceConfigEnvVarName reports external-service connection and credential
// env vars (such as *_DSN, *_URL, *_ADDR, *_TOKEN) that integration-test setup
// helpers use to skip when a backing service is absent rather than to gate a
// scale or performance drill.
func isServiceConfigEnvVarName(name string) bool {
	for _, w := range splitWords(name) {
		switch w {
		case "dsn", "url", "uri", "addr", "address", "host", "port",
			"endpoint", "socket", "sock", "token", "secret", "password",
			"credentials":
			return true
		}
	}
	return false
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
		// Timezone conversions preserve a live wall-clock reading; Add,
		// AddDate, Round, and Truncate produce offset or quantized anchors.
		if isTimeMethod(fc.pass, e, "UTC", "Local", "In") {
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

// inPollingLoopExpr reports whether the expression at fc.stack[len-1] sits
// inside a polling loop condition: a ForStmt.Cond without a counter
// post-statement (`for time.Since(start) < timeout`, `for ;
// time.Since(start) < timeout; sleep()`, or `for start := time.Now();
// time.Since(start) < timeout; sleep()`), an `if` that exits an enclosing
// polling loop (not a counted for-loop or range loop), or a testify
// Eventually/Never callback.
func (fc *funcChecker) inPollingLoopExpr() bool {
	if fc.inTestifyPollingCallback() {
		return true
	}
	for i := len(fc.stack) - 2; i >= 0; i-- {
		switch p := fc.stack[i].(type) {
		case *ast.ForStmt:
			return i+1 < len(fc.stack) && p.Cond == fc.stack[i+1] && postUpdatedObj(fc.pass, p.Post) == nil
		case *ast.IfStmt:
			if i+1 < len(fc.stack) && p.Cond == fc.stack[i+1] && bodyExitsLoop(fc.pass, p.Body) && hasEnclosingPollLoop(fc.pass, fc.stack[:i]) {
				return true
			}
			return false
		case *ast.BlockStmt, *ast.FuncLit:
			return false
		}
	}
	return false
}

func (fc *funcChecker) inTestifyPollingCallback() bool {
	if fc.pollingDepth > 0 {
		return true
	}
	for i := len(fc.stack) - 1; i >= 1; i-- {
		lit, ok := fc.stack[i].(*ast.FuncLit)
		if !ok {
			continue
		}
		for j := i - 1; j >= 0; j-- {
			if _, ok := fc.stack[j].(*ast.ParenExpr); ok {
				continue
			}
			call, ok := fc.stack[j].(*ast.CallExpr)
			if ok && astutil.IsTestifyFunc(fc.pass, call, astutil.TestifyPollingFuncs...) {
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

func checkMemProbe(pass *analysis.Pass, call *ast.CallExpr, inBubble bool, reportf func(token.Pos, string, ...any)) {
	switch {
	case astutil.IsPackageFunc(pass, call, "testing", "AllocsPerRun"),
		astutil.IsPackageFunc(pass, call, "runtime", "ReadMemStats"),
		astutil.IsPackageFunc(pass, call, "runtime/debug", "ReadGCStats"):
		reportf(call.Pos(), "%s probes process-global allocations or memory in a Test function; move memory/allocation checks to func Benchmark* with b.ReportAllocs() and -benchmem", astutil.CalleeName(pass, call))
	case astutil.IsPackageFunc(pass, call, "runtime/debug", "SetMemoryLimit"):
		if v, ok := constantInt64(pass, astutil.ArgAt(call, 0)); ok && v < 0 {
			return
		}
		reportf(call.Pos(), "debug.SetMemoryLimit changes the process-wide memory limit in a Test function; move it to func Benchmark*")
	case astutil.IsPackageFunc(pass, call, "go.kenn.io/kit/growthtest", "Allocs"):
		reportf(call.Pos(), "growthtest.Allocs probes process-global allocations in a Test function; move allocation checks to func Benchmark* with b.ReportAllocs() and -benchmem")
	case astutil.IsPackageFunc(pass, call, "go.kenn.io/kit/growthtest", "Fastest"):
		if !inBubble {
			reportf(call.Pos(), "growthtest.Fastest measures wall-clock duration in a Test function; move timing measurements to func Benchmark* or use a deterministic counter")
		}
	case isNamedTypeMethod(pass, call, "os", "File", "Truncate"):
		if size, ok := constantInt64(pass, astutil.ArgAt(call, 0)); ok && size >= largeTruncateBytes {
			reportf(call.Pos(), "os.File.Truncate(%d) creates a multi-megabyte fixture in a Test function; use a smaller fixture in Test* or move to func Benchmark*", size)
		}
	}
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
	var stack []bool
	nestedLoopDepth := 0
	ast.Inspect(node, func(n ast.Node) bool {
		if n == nil {
			if len(stack) > 0 {
				if stack[len(stack)-1] {
					nestedLoopDepth--
				}
				stack = stack[:len(stack)-1]
			}
			return false
		}
		if found {
			return false
		}
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		isLoop := false
		switch cur := n.(type) {
		case *ast.ForStmt, *ast.RangeStmt:
			isLoop = true
			nestedLoopDepth++
		case *ast.BranchStmt:
			switch cur.Tok {
			case token.GOTO:
				found = true
				return false
			case token.CONTINUE:
				if (cur.Label == nil && nestedLoopDepth == 0) || (cur.Label != nil && cur.Label.Name == loopLabel) {
					found = true
					return false
				}
			default:
			}
		}
		stack = append(stack, isLoop)
		return true
	})
	return found
}

// constantForLoopIterations extracts the bound expression, bound value (for
// byte-size exemptions such as `for i := 1; i < 4096; i++`), and constant
// iteration count of a linear C-style for loop.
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
	if !ok {
		return nil, 0, 0, false
	}
	if origins.addrTaken[loopObj] || (stmt.Body != nil && slices.ContainsFunc(origins.writes[loopObj], func(w intWrite) bool {
		return w.node != stmt.Post && w.node.Pos() >= stmt.Body.Pos() && w.node.Pos() < stmt.Body.End()
	})) {
		return nil, 0, 0, false
	}

	var start int64
	var initExpr ast.Expr
	if expr := loopInitExpr(stmt.Init, loopObj, pass); expr != nil {
		v, ok := origins.resolveInt64(expr, curFunc)
		if !ok {
			return nil, 0, 0, false
		}
		start = v
		initExpr = expr
	} else if stmt.Init == nil {
		// When Init is omitted (`k := 4990; for ; k < 5000; k++`), only count
		// iterations when loopObj's entry value is proven and stmt.Post is its
		// only mutation.
		v, ok := origins.omittedInitStart(loopObj, stmt, curFunc)
		if !ok {
			return nil, 0, 0, false
		}
		start = v
	} else {
		return nil, 0, 0, false
	}

	boundVal, ok := origins.resolveInt64(boundExpr, curFunc)
	if !ok {
		return nil, 0, 0, false
	}

	switch {
	case step > 0 && (op == token.LSS || op == token.LEQ):
		if op == token.LSS {
			if boundVal <= start {
				return nil, 0, 0, false
			}
			return boundExpr, boundVal, (boundVal - start + step - 1) / step, true
		}
		if boundVal < start {
			return nil, 0, 0, false
		}
		return boundExpr, boundVal, (boundVal-start)/step + 1, true

	case step < 0 && (op == token.GTR || op == token.GEQ):
		negStep := -step
		if initExpr == nil {
			initExpr = loopVar
		}
		if op == token.GTR {
			if start <= boundVal {
				return nil, 0, 0, false
			}
			return initExpr, start, (start - boundVal + negStep - 1) / negStep, true
		}
		if start < boundVal {
			return nil, 0, 0, false
		}
		return initExpr, start, (start-boundVal)/negStep + 1, true
	}
	return nil, 0, 0, false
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
func linearLoopStepFromPost(pass *analysis.Pass, post ast.Stmt, origins *funcOrigins, curFunc *ast.FuncLit) (types.Object, int64, bool) {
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
			switch bin.Op {
			case token.ADD:
				if lhs, ok := ast.Unparen(bin.X).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(lhs) == loopObj {
					v, ok := origins.resolveInt64(bin.Y, curFunc)
					return loopObj, v, ok
				}
				if rhs, ok := ast.Unparen(bin.Y).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(rhs) == loopObj {
					v, ok := origins.resolveInt64(bin.X, curFunc)
					return loopObj, v, ok
				}
			case token.SUB:
				if lhs, ok := ast.Unparen(bin.X).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(lhs) == loopObj {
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
	if bound <= maxUncheckedPowerOfTwo && bodyOnlyWritesImagePixels(pass, body) {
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

func bodyOnlyWritesImagePixels(pass *analysis.Pass, body *ast.BlockStmt) bool {
	if body == nil {
		return false
	}
	wrotePixel := false
	hasOtherCall := false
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
	if !ok || m.Pkg() == nil {
		return false
	}
	return m.Pkg().Path() == "image" || m.Pkg().Path() == "image/draw"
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

type namedCTE struct {
	name           string
	nameQuoted     bool
	firstCol       string
	firstColQuoted bool
	hasColList     bool
	body           string
	identBody      string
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
	// Preserve quoted identifiers with identical byte offsets so CTE names and
	// FROM/JOIN relation references work on quoted names without un-masking
	// strings or comments.
	identMasked := sqlmask.Mask(sql, false)
	var maxRec int64
	for i, loc := range locs {
		end := len(masked)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		ctes, rest := parseRecursiveCTEBodies(masked[loc[1]:end], identMasked[loc[1]:end])
		for _, cte := range ctes {
			rows := recursiveCTERows(cte, rest)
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

// parseRecursiveCTEBodies extracts the name and balanced `AS (...)` body of
// each CTE following `WITH RECURSIVE` in already-masked SQL, and returns the
// remainder of the current SQL statement (up to the first top-level semicolon).
func parseRecursiveCTEBodies(maskedSeg, identSeg string) (ctes []namedCTE, tail string) {
	pos := 0
	for pos < len(maskedSeg) {
		pos = skipSpaces(identSeg, pos)
		var name string
		var nameQuoted bool
		if ident, nextPos, quoted, ok := readSQLIdent(identSeg, pos); ok {
			name = ident
			nameQuoted = quoted
			pos = nextPos
		}
		var firstCol string
		var firstColQuoted bool
		var hasColList bool
		pos = skipSpaces(maskedSeg, pos)
		if pos < len(maskedSeg) && maskedSeg[pos] == '(' {
			if colClose := sqlmask.MatchParen(maskedSeg, pos); colClose > pos {
				hasColList = true
				colPos := skipSpaces(identSeg, pos+1)
				if col, _, colQuoted, ok := readSQLIdent(identSeg, colPos); ok {
					firstCol = col
					firstColQuoted = colQuoted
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
		ctes = append(ctes, namedCTE{
			name:           name,
			nameQuoted:     nameQuoted,
			firstCol:       firstCol,
			firstColQuoted: firstColQuoted,
			hasColList:     hasColList,
			body:           maskedSeg[asIdx+1 : closeIdx],
			identBody:      identSeg[asIdx+1 : closeIdx],
		})
		pos = skipSpaces(maskedSeg, closeIdx+1)
		if pos < len(maskedSeg) && maskedSeg[pos] == ',' {
			pos++
			continue
		}
		break
	}
	stmtEnd := findTopLevelSemicolon(maskedSeg, pos)
	return ctes, maskedSeg[pos:stmtEnd]
}

// recursiveCTERows returns the generated row count for a single masked
// recursive CTE when it is a self-referencing linear numeric counter generator
// (`SELECT/VALUES <start> UNION [ALL] SELECT <col> + <step> FROM <name> ...`).
// Non-recursive sibling CTEs, hierarchy/graph CTEs, non-linear recurrences,
// and expressions whose row count cannot be established return 0.
func recursiveCTERows(cte namedCTE, outerStmt string) int64 {
	unionLoc := unionSplitRE.FindStringIndex(cte.body)
	if unionLoc == nil {
		return 0
	}
	seedPart := cte.body[:unionLoc[0]]
	seedIdentPart := cte.identBody[:unionLoc[0]]
	recPart := cte.body[unionLoc[1]:]
	recIdentPart := cte.identBody[unionLoc[1]:]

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
	// Ensure the recursive counter corresponds to the first projected column
	// seeded by start (avoiding mispaired multi-column recurrences).
	switch {
	case cte.hasColList:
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
		if bounded {
			rows = r
			hasWhereBound = true
		}
	}

	if hasWhereBound {
		// Only a LIMIT inside the recursive member caps recursive generation;
		// an outer LIMIT (such as `SELECT count(*) FROM n LIMIT 1`) does not
		// stop the CTE from materializing its rows.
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

// readSQLIdent reads an unquoted or quoted SQL identifier ("...", `...`,
// [...]) starting at pos in identifier-preserving masked SQL.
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
		for i := pos + 1; i < len(s); {
			if s[i] == closing {
				if i+1 < len(s) && s[i+1] == closing {
					b.WriteByte(closing)
					i += 2
					continue
				}
				return b.String(), i + 1, true, true
			}
			b.WriteByte(s[i])
			i++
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

// parseRecursiveSeed extracts the starting integer, optional first-column
// alias (preserving quoted identifiers from identSeed), and whether the seed
// projects multiple columns.
func parseRecursiveSeed(maskedSeed, identSeed string) (start int64, alias string, aliasQuoted, multiCol, ok bool) {
	m := recursiveSeedStartRE.FindStringSubmatchIndex(maskedSeed)
	if len(m) != 4 {
		return 0, "", false, false, false
	}
	if m[1] < len(maskedSeed) && (maskedSeed[m[1]] == '.' || isSQLIdentPart(maskedSeed[m[1]])) {
		return 0, "", false, false, false
	}
	v, err := parseSQLInt(maskedSeed[m[2]:m[3]])
	if err != nil {
		return 0, "", false, false, false
	}
	pos := skipSpaces(identSeed, m[1])
	if pos < len(maskedSeed) {
		switch maskedSeed[pos] {
		case ',':
			return v, "", false, true, true
		case ')':
			return v, "", false, false, true
		}
		word, next, quoted, idOK := readSQLIdent(identSeed, pos)
		if !idOK {
			return 0, "", false, false, false
		}
		if !quoted && strings.EqualFold(word, "as") {
			pos = skipSpaces(identSeed, next)
			a, next2, aq, aOK := readSQLIdent(identSeed, pos)
			if !aOK {
				return 0, "", false, false, false
			}
			alias, aliasQuoted, pos = a, aq, next2
		} else if !quoted && (strings.EqualFold(word, "from") || strings.EqualFold(word, "where")) {
			return 0, "", false, false, false
		} else {
			alias, aliasQuoted, pos = word, quoted, next
		}
		pos = skipSpaces(maskedSeed, pos)
		if pos < len(maskedSeed) {
			switch maskedSeed[pos] {
			case ',':
				multiCol = true
			case ')':
			default:
				return 0, "", false, false, false
			}
		}
	}
	return v, alias, aliasQuoted, multiCol, true
}

// recPartReferencesOnlySelf reports whether recPart's top-level FROM clause
// reads only cteName as a single relation with no JOINs, comma-joins, or extra
// relations that could filter or stop recursion early.
func recPartReferencesOnlySelf(recMasked, recIdent, cteName string, cteQuoted bool) bool {
	depth := 0
	inFrom := false
	expectRel := false
	matchedSelf := false
	relCount := 0
	for i := 0; i < len(recMasked); {
		ch := recMasked[i]
		if ch == '(' {
			if depth == 0 && inFrom && expectRel {
				relCount++
				expectRel = false
			}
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
		if depth > 0 {
			i++
			continue
		}
		if ch == ';' {
			break
		}
		if inFrom && ch == ',' {
			// Comma-join adds another relation that can restrict recursion.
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
			after := skipSpaces(recIdent, next)
			// Skip schema-qualified tables (CTEs are unqualified) and table-valued functions.
			if after < len(recIdent) && recIdent[after] == '.' {
				after = skipSpaces(recIdent, after+1)
				if _, next2, _, ok2 := readSQLIdent(recIdent, after); ok2 {
					i = next2
				} else {
					i = after
				}
				expectRel = false
				continue
			}
			if after < len(recIdent) && recIdent[after] == '(' {
				expectRel = false
				i = next
				continue
			}
			if sqlCTENameMatches(cteName, cteQuoted, ident, quoted) {
				matchedSelf = true
			}
			expectRel = false
			i = next
			continue
		}
		if isSQLIdentStart(ch) {
			word, next, _, _ := readSQLIdent(recMasked, i)
			i = next
			if !inFrom {
				if strings.EqualFold(word, "from") {
					inFrom = true
					expectRel = true
				}
				continue
			}
			switch strings.ToLower(word) {
			case "where", "group", "having", "order", "limit", "offset", "fetch", "union", "intersect", "except", "window", "returning":
				return matchedSelf && relCount == 1
			case "join":
				// Any JOIN adds another relation that can restrict recursion.
				return false
			}
			continue
		}
		i++
	}
	return matchedSelf && relCount == 1
}

// scanTopLevelWords walks already-masked SQL, calling fn for each depth-0
// identifier and each top-level `;` (passed as ";"), stopping early when fn
// returns false.
func scanTopLevelWords(s string, fn func(word string, start, end int) bool) {
	depth := 0
	for i := 0; i < len(s); {
		ch := s[i]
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
		if depth == 0 && ch == ';' {
			if !fn(";", i, i+1) {
				return
			}
			i++
			continue
		}
		if depth == 0 && isSQLIdentStart(ch) {
			j := i + 1
			for j < len(s) && isSQLIdentPart(s[j]) {
				j++
			}
			if !fn(s[i:j], i, j) {
				return
			}
			i = j
			continue
		}
		i++
	}
}

// extractTopLevelWhere returns the balanced condition slice following a
// top-level WHERE keyword in already-masked SQL, stopping before the next
// top-level clause keyword or semicolon.
func extractTopLevelWhere(s string) (string, bool) {
	whereEnd := -1
	clauseEnd := len(s)
	scanTopLevelWords(s, func(word string, start, end int) bool {
		if whereEnd < 0 {
			if strings.EqualFold(word, "where") {
				whereEnd = end
			}
			return true
		}
		if word == ";" {
			clauseEnd = start
			return false
		}
		switch strings.ToLower(word) {
		case "group", "having", "order", "limit", "offset", "fetch", "union", "intersect", "except":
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

// splitTopLevelKeyword splits already-masked SQL on top-level occurrences of
// keyword (case-insensitive, paren depth 0).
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
	parts = append(parts, s[partStart:])
	return parts
}

func parseWhereOr(s, counterCol string, start, step int64) (rows int64, bounded, uncertain bool) {
	branches := splitTopLevelKeyword(s, "or")
	for _, br := range branches {
		r, b, u := parseWhereAnd(br, counterCol, start, step)
		if u {
			return 0, false, true
		}
		if !b {
			// An unbounded OR branch leaves the disjunction unbounded.
			return 0, false, false
		}
		if !bounded || r > rows {
			rows = r
			bounded = true
		}
	}
	return rows, bounded, false
}

func parseWhereAnd(s, counterCol string, start, step int64) (rows int64, bounded, uncertain bool) {
	conjuncts := splitTopLevelKeyword(s, "and")
	for _, cj := range conjuncts {
		r, b, u := parseWhereAtom(cj, counterCol, start, step)
		if u {
			return 0, false, true
		}
		if b && (!bounded || r < rows) {
			rows = r
			bounded = true
		}
	}
	return rows, bounded, false
}

func parseWhereAtom(s, counterCol string, start, step int64) (rows int64, bounded, uncertain bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		// An empty atom after masking (such as a quoted boolean column `"keep"`)
		// can still stop recursion early, so treat it as uncertain.
		return 0, false, true
	}
	if len(s) >= 2 && s[0] == '(' && sqlmask.MatchParen(s, 0) == len(s)-1 {
		return parseWhereOr(strings.TrimSpace(s[1:len(s)-1]), counterCol, start, step)
	}
	if m := standaloneWhereBoundRE.FindStringSubmatch(s); len(m) == 4 && strings.EqualFold(m[1], counterCol) {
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
	// A literal lower bound already satisfied by the seed value (`x > 0` or
	// `x >= 1` for start = 1 with step > 0) holds for every row and does not
	// stop recursion early.
	var lowLit string
	var strict bool
	if m := standaloneWhereLowerRE.FindStringSubmatch(s); len(m) == 4 && strings.EqualFold(m[1], counterCol) {
		lowLit, strict = m[3], m[2] == ">"
	} else if m := standaloneWhereRevLowerRE.FindStringSubmatch(s); len(m) == 4 && strings.EqualFold(m[3], counterCol) {
		lowLit, strict = m[1], m[2] == "<"
	}
	if lowLit != "" {
		if low, err := parseSQLInt(lowLit); err == nil && (start > low || (!strict && start == low)) {
			return 0, false, false
		}
	}
	// Any other predicate (another counter column such as `y < 5`, a quoted
	// counter predicate, equality, inequality, IN, BETWEEN, arithmetic) can
	// stop recursion early, so mark the row count uncertain.
	return 0, false, true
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

// minSQLLimit returns the smallest standalone top-level literal LIMIT across
// parts. Nested subquery LIMITs (depth > 0) are ignored so a scalar subquery's
// `LIMIT 1` does not mask an outer recursive query. When any top-level LIMIT
// uses a non-literal expression (such as `LIMIT 5000 / 1000` or
// `LIMIT 5000::int`), uncertain is true so callers skip counting instead of
// misreading the prefix.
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
			// Reject numeric prefixes of floats or scientific notation (`5000.5`, `5000e-3`).
			if len(after) > 0 && (after[0] == '.' || isSQLIdentPart(after[0])) {
				uncertain = true
				return false
			}
			rest := strings.TrimLeft(after, " \t\n\r")
			if len(rest) > 0 && isSQLExprContinuation(rest[0]) {
				uncertain = true
				return false
			}
			lim, err := parseSQLInt(tail[m[2]:m[3]])
			if err != nil || lim < 0 {
				uncertain = true
				return false
			}
			if !found || lim < minLim {
				minLim = lim
				found = true
			}
			return true
		})
		if uncertain {
			return 0, false, true
		}
	}
	return minLim, found, false
}

func isSQLExprContinuation(b byte) bool {
	switch b {
	case '+', '-', '*', '/', '%', '<', '>', '&', '|', '^', ':', '(':
		return true
	default:
		return false
	}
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
			"drill", "drills",
			"volume", "gigabyte":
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
	return isTestingType(sig.Params().At(0).Type(), "T")
}

func isTestingType(typ types.Type, names ...string) bool {
	if typ == nil {
		return false
	}
	typ = types.Unalias(typ)
	isPtr := false
	if ptr, ok := typ.(*types.Pointer); ok {
		isPtr = true
		typ = types.Unalias(ptr.Elem())
	}
	named, ok := typ.(*types.Named)
	if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != "testing" || !slices.Contains(names, named.Obj().Name()) {
		return false
	}
	if named.Obj().Name() == "T" {
		return isPtr
	}
	return !isPtr
}

func isTestingSkip(pass *analysis.Pass, call *ast.CallExpr) bool {
	return isTestingMethod(pass, call, "Skip", "Skipf", "SkipNow")
}

func testingParamObj(pass *analysis.Pass, params *ast.FieldList) types.Object {
	if params == nil {
		return nil
	}
	for _, field := range params.List {
		for _, name := range field.Names {
			if name.Name == "_" {
				continue
			}
			if obj := pass.TypesInfo.Defs[name]; obj != nil && isTestingType(obj.Type(), "T", "TB") {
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
