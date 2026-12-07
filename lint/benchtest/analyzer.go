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
	for _, fn := range testFuncs {
		testSigs[fn] = checkTestFunc(pass, fn, inBubble)
	}

	if len(testFuncs) > 0 && len(helperDecls) > 0 {
		reach := reachableTestHelpers(pass, testFuncs, helperDecls, inBubble)
		exemptReturnedLits := map[*ast.FuncLit]bool{}
		bubbleReturnedLits := map[*ast.FuncLit]bool{}
		for lit := range reach.returnedLits {
			if !reach.returnedLitOutsideTiming[lit] {
				exemptReturnedLits[lit] = true
			}
			if !reach.returnedLitOutsideBubble[lit] {
				bubbleReturnedLits[lit] = true
			}
		}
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
			s := bodyHelperSummary(pass, fn.Body, testingParamObj(pass, fn.Type.Params), helpers, helperReturns, inBubble)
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
		edges := bodyHelperSummary(pass, fn.Body, testingParamObj(pass, fn.Type.Params), helpers, helperReturns, inBubble).edges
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

type helperBind struct {
	helpers    map[types.Object]bool
	lits       []*ast.FuncLit
	retEdges   []helperEdge
	testTarget types.Object
	unknown    bool
}

func (b *helperBind) onlyLits() bool {
	return len(b.lits) > 0 && len(b.helpers) == 0 && len(b.retEdges) == 0 && !b.unknown
}

func (b *helperBind) clone() *helperBind {
	return &helperBind{
		helpers:    maps.Clone(b.helpers),
		lits:       slices.Clone(b.lits),
		retEdges:   slices.Clone(b.retEdges),
		testTarget: b.testTarget,
		unknown:    b.unknown,
	}
}

func (b *helperBind) mergeFrom(other *helperBind) bool {
	changed := false
	for h := range other.helpers {
		if !b.helpers[h] {
			if b.helpers == nil {
				b.helpers = map[types.Object]bool{}
			}
			b.helpers[h] = true
			changed = true
		}
	}
	for _, lit := range other.lits {
		if !slices.Contains(b.lits, lit) {
			b.lits = append(b.lits, lit)
			changed = true
		}
	}
	for _, re := range other.retEdges {
		if !slices.Contains(b.retEdges, re) {
			b.retEdges = append(b.retEdges, re)
			changed = true
		}
	}
	if other.testTarget != nil {
		if b.testTarget == nil && !b.unknown {
			b.testTarget = other.testTarget
			changed = true
		} else if b.testTarget != other.testTarget {
			b.testTarget = nil
			if !b.unknown {
				b.unknown = true
				changed = true
			}
		}
	}
	if other.unknown && !b.unknown {
		b.unknown = true
		changed = true
	}
	return changed
}

func cloneBindMap(m map[types.Object]*helperBind) map[types.Object]*helperBind {
	out := make(map[types.Object]*helperBind, len(m))
	for k, v := range m {
		out[k] = v.clone()
	}
	return out
}

func mergeBindMaps(dst, src map[types.Object]*helperBind) bool {
	changed := false
	for k, v := range src {
		cur, ok := dst[k]
		if !ok {
			dst[k] = v.clone()
			changed = true
			continue
		}
		if cur.mergeFrom(v) {
			changed = true
		}
	}
	return changed
}

func clauseEndsInFallthrough(body []ast.Stmt) bool {
	if len(body) == 0 {
		return false
	}
	last := body[len(body)-1]
	for {
		lbl, ok := last.(*ast.LabeledStmt)
		if !ok {
			break
		}
		last = lbl.Stmt
	}
	br, ok := last.(*ast.BranchStmt)
	return ok && br.Tok == token.FALLTHROUGH
}

// bodyHelperSummary extracts references from body to package-local helpers along
// with each reference's bubble and testify-polling context, plus per-result
// helper edges for any function values returned by body. Local variable
// assignments, closures, defers, cleanups, loops, subtests, and returns are
// tracked flow-sensitively so unconditional reassignments replace earlier
// bindings while conditional branches merge all reachable possibilities.
func bodyHelperSummary(
	pass *analysis.Pass,
	body *ast.BlockStmt,
	rootTestObj types.Object,
	helpers map[types.Object]*ast.FuncDecl,
	helperReturns map[types.Object][][]helperEdge,
	inBubble func(ast.Node) bool,
) helperSummary {
	localVars := map[types.Object]bool{}
	litOwnedVars := map[*ast.FuncLit]map[types.Object]bool{}
	var litStack []*ast.FuncLit
	addDef := func(id *ast.Ident) {
		if id != nil && id.Name != "_" {
			if obj := pass.TypesInfo.Defs[id]; obj != nil {
				localVars[obj] = true
				for _, lit := range litStack {
					if litOwnedVars[lit] == nil {
						litOwnedVars[lit] = map[types.Object]bool{}
					}
					litOwnedVars[lit][obj] = true
				}
			}
		}
	}
	var collectDefs func(ast.Node)
	collectDefs = func(root ast.Node) {
		ast.Inspect(root, func(n ast.Node) bool {
			if n == nil {
				return false
			}
			if lit, ok := n.(*ast.FuncLit); ok && n != root {
				litStack = append(litStack, lit)
				for _, list := range []*ast.FieldList{lit.Type.Params, lit.Type.Results} {
					if list == nil {
						continue
					}
					for _, field := range list.List {
						for _, id := range field.Names {
							addDef(id)
						}
					}
				}
				collectDefs(lit.Body)
				litStack = litStack[:len(litStack)-1]
				return false
			}
			switch node := n.(type) {
			case *ast.AssignStmt:
				if node.Tok == token.DEFINE {
					for _, lhs := range node.Lhs {
						if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
							addDef(id)
						}
					}
				}
			case *ast.ValueSpec:
				for _, id := range node.Names {
					addDef(id)
				}
			case *ast.RangeStmt:
				if node.Tok == token.DEFINE {
					for _, expr := range []ast.Expr{node.Key, node.Value} {
						if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
							addDef(id)
						}
					}
				}
			}
			return true
		})
	}
	collectDefs(body)

	extractDirectRef := func(rhs ast.Expr) (types.Object, *ast.FuncLit) {
		switch u := ast.Unparen(rhs).(type) {
		case *ast.FuncLit:
			return nil, u
		case *ast.Ident:
			return pass.TypesInfo.Uses[u], nil
		case *ast.SelectorExpr:
			if obj := pass.TypesInfo.Uses[u.Sel]; obj != nil && helpers[obj] != nil {
				return obj, nil
			}
		}
		return nil, nil
	}

	funcLitParamAt := func(lit *ast.FuncLit, idx int) types.Object {
		if lit.Type.Params == nil {
			return nil
		}
		pos := 0
		for _, field := range lit.Type.Params.List {
			if _, variadic := field.Type.(*ast.Ellipsis); variadic {
				return nil
			}
			n := max(len(field.Names), 1)
			for k := range n {
				if pos == idx {
					if k < len(field.Names) && field.Names[k].Name != "_" {
						return pass.TypesInfo.Defs[field.Names[k]]
					}
					return nil
				}
				pos++
			}
		}
		return nil
	}

	isFuncTypeExpr := func(expr ast.Expr) bool {
		if tv, ok := pass.TypesInfo.Types[expr]; ok && tv.Type != nil {
			_, isSig := tv.Type.Underlying().(*types.Signature)
			return isSig
		}
		return false
	}

	type litWalkKey struct {
		lit       *ast.FuncLit
		inBubble  bool
		inPolling bool
	}
	type queuedCall struct {
		callee      *helperBind
		args        map[int]*helperBind
		inBubble    bool
		inPolling   bool
		conditional bool
		chain       []*ast.FuncLit
	}
	type createdLitEntry struct {
		lit   *ast.FuncLit
		fresh bool
	}
	type loopCtx struct {
		label          string
		isLoop         bool
		breakStates    []map[types.Object]*helperBind
		continueStates []map[types.Object]*helperBind
	}
	type walkFrame struct {
		parent            *walkFrame
		testObj           types.Object
		ownCleanups       bool
		isSubtest         bool
		exitStates        []map[types.Object]*helperBind
		returnBinds       []*helperBind
		defers            []queuedCall
		cleanups          *[]queuedCall
		createdLits       []createdLitEntry
		loops             []*loopCtx
		inBranch          bool
		calledParallel    bool
		parallelUncond    bool
		parallelSyncState map[types.Object]*helperBind
		parallelPostState map[types.Object]*helperBind
	}

	mergeReturnBinds := func(dst *[]*helperBind, src []*helperBind) {
		for i, b := range src {
			if b == nil {
				continue
			}
			for len(*dst) <= i {
				*dst = append(*dst, nil)
			}
			if (*dst)[i] == nil {
				(*dst)[i] = b.clone()
			} else {
				(*dst)[i].mergeFrom(b)
			}
		}
	}

	isKnownTestObj := func(obj types.Object, frame *walkFrame) bool {
		if obj == nil {
			return false
		}
		for f := frame; f != nil; f = f.parent {
			if f.testObj == obj {
				return true
			}
		}
		return false
	}

	resolveTestFrame := func(recv ast.Expr, state map[types.Object]*helperBind, frame *walkFrame) *walkFrame {
		if recv == nil {
			return nil
		}
		id, ok := ast.Unparen(recv).(*ast.Ident)
		if !ok {
			return nil
		}
		obj := pass.TypesInfo.Uses[id]
		if obj == nil {
			return nil
		}
		if b := state[obj]; b != nil && b.testTarget != nil {
			obj = b.testTarget
		}
		for f := frame; f != nil; f = f.parent {
			if f.ownCleanups && f.testObj == obj {
				return f
			}
		}
		return nil
	}

	inBranchTo := func(from, target *walkFrame) bool {
		for f := from; f != nil; f = f.parent {
			if f.inBranch || len(f.exitStates) > 0 {
				return true
			}
			if f == target {
				return false
			}
		}
		return false
	}

	edgeSet := map[helperEdge]bool{}
	activeEdges := edgeSet
	litEnvs := map[*ast.FuncLit]map[types.Object]*helperBind{}
	activeLits := map[litWalkKey]bool{}
	draining := false
	var drainChain []*ast.FuncLit

	var walkBlock func(blk *ast.BlockStmt, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling bool) bool
	var walkStmtWithLabel func(stmt ast.Stmt, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling bool, label string) bool
	var walkStmt func(stmt ast.Stmt, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling bool) bool
	var walkExpr func(expr ast.Expr, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling bool)
	var walkLit func(
		lit *ast.FuncLit,
		callerState map[types.Object]*helperBind,
		params map[int]*helperBind,
		useInBubble, useInPolling, replaceCaller bool,
		parentFrame *walkFrame,
		ownCleanups, isSubtest bool,
	) []*helperBind
	var emitBinding func(b *helperBind, useInBubble, useInPolling bool, state map[types.Object]*helperBind, frame *walkFrame, sync, ownCleanups, isSubtest bool, params map[int]*helperBind)
	var evalCall func(e *ast.CallExpr, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling, emitReturn bool) []*helperBind

	emitAll := func(binds []*helperBind, useInBubble, useInPolling bool, state map[types.Object]*helperBind, frame *walkFrame) {
		for _, rb := range binds {
			emitBinding(rb, useInBubble, useInPolling, state, frame, false, false, false, nil)
		}
	}

	enqueueCall := func(queue *[]queuedCall, qc queuedCall) {
		if draining {
			qc.chain = slices.Clone(drainChain)
		}
		*queue = append(*queue, qc)
	}

	drainQueuedCalls := func(queue *[]queuedCall, state map[types.Object]*helperBind, frame *walkFrame) {
		savedDraining := draining
		savedChain := drainChain
		draining = true
		for len(*queue) > 0 {
			qc := (*queue)[len(*queue)-1]
			*queue = (*queue)[:len(*queue)-1]
			if qc.callee == nil {
				continue
			}
			filtered := qc.callee
			if len(qc.chain) > 0 && len(qc.callee.lits) > 0 {
				var pending []*ast.FuncLit
				for _, lit := range qc.callee.lits {
					if !slices.Contains(qc.chain, lit) {
						pending = append(pending, lit)
					}
				}
				if len(pending) != len(qc.callee.lits) {
					if len(pending) == 0 && len(qc.callee.helpers) == 0 && len(qc.callee.retEdges) == 0 {
						continue
					}
					filtered = &helperBind{
						helpers:  qc.callee.helpers,
						lits:     pending,
						retEdges: qc.callee.retEdges,
						unknown:  qc.callee.unknown,
					}
				}
			}
			drainChain = qc.chain
			emitBinding(filtered, qc.inBubble, qc.inPolling, state, frame, !qc.conditional, false, false, qc.args)
		}
		drainChain = savedChain
		draining = savedDraining
	}

	refreshCreatedLits := func(created []createdLitEntry, exitState map[types.Object]*helperBind, keep func(types.Object) bool) {
		for _, ce := range created {
			env := litEnvs[ce.lit]
			if env == nil {
				env = map[types.Object]*helperBind{}
				litEnvs[ce.lit] = env
			}
			for k, v := range exitState {
				if keep != nil && !keep(k) {
					continue
				}
				if ce.fresh {
					env[k] = v.clone()
				} else if cur, ok := env[k]; !ok {
					env[k] = v.clone()
				} else {
					cur.mergeFrom(v)
				}
			}
		}
	}

	runBody := func(blk *ast.BlockStmt, state map[types.Object]*helperBind, frame *walkFrame, useInBubble, useInPolling, drainCleanups bool) map[types.Object]*helperBind {
		if !walkBlock(blk, state, frame, useInBubble, useInPolling) {
			frame.exitStates = append(frame.exitStates, state)
		}
		exitState := map[types.Object]*helperBind{}
		for _, es := range frame.exitStates {
			mergeBindMaps(exitState, es)
		}
		drainQueuedCalls(&frame.defers, exitState, frame)
		if frame.parallelPostState != nil {
			mergeBindMaps(exitState, frame.parallelPostState)
		}
		if drainCleanups {
			drainQueuedCalls(frame.cleanups, exitState, frame)
		}
		return exitState
	}

	// walkLit runs a closure literal with the caller's live bindings (falling
	// back to declaration-time captures only for names absent from callerState),
	// merges all reachable return and fall-through exit states, runs deferred
	// calls at exit, refreshes escaping child-closure captures, and propagates
	// captured-variable writes back to callerState.
	walkLit = func(
		lit *ast.FuncLit,
		callerState map[types.Object]*helperBind,
		params map[int]*helperBind,
		useInBubble, useInPolling, replaceCaller bool,
		parentFrame *walkFrame,
		ownCleanups, isSubtest bool,
	) []*helperBind {
		key := litWalkKey{lit: lit, inBubble: useInBubble, inPolling: useInPolling}
		if activeLits[key] {
			return nil
		}
		activeLits[key] = true
		savedDrainChain := drainChain
		if draining {
			drainChain = append(slices.Clone(drainChain), lit)
		}
		litState := cloneBindMap(callerState)
		for k, v := range litEnvs[lit] {
			if _, exists := litState[k]; !exists {
				litState[k] = v.clone()
			}
		}
		for argIdx, b := range params {
			if p := funcLitParamAt(lit, argIdx); p != nil {
				litState[p] = b.clone()
			}
		}

		cleanups := parentFrame.cleanups
		var childTestObj types.Object
		if ownCleanups {
			localCleanups := make([]queuedCall, 0)
			cleanups = &localCleanups
			childTestObj = testingParamObj(pass, lit.Type.Params)
		}
		childFrame := &walkFrame{
			parent:      parentFrame,
			testObj:     childTestObj,
			ownCleanups: ownCleanups,
			isSubtest:   isSubtest,
			cleanups:    cleanups,
		}
		exitState := runBody(lit.Body, litState, childFrame, useInBubble, useInPolling, ownCleanups)
		drainChain = savedDrainChain
		delete(activeLits, key)

		owned := litOwnedVars[lit]
		refreshCreatedLits(childFrame.createdLits, exitState, func(k types.Object) bool { return owned[k] })
		parentFrame.createdLits = append(parentFrame.createdLits, childFrame.createdLits...)

		writebackState := exitState
		writeReplace := replaceCaller
		if childFrame.calledParallel {
			// Post-t.Parallel() writes run after the parent body returns and
			// become visible to the enclosing test scope's cleanup phase.
			for f := parentFrame; f != nil; f = f.parent {
				if f.ownCleanups {
					if f.parallelPostState == nil {
						f.parallelPostState = map[types.Object]*helperBind{}
					}
					for k, v := range exitState {
						if owned[k] {
							continue
						}
						if cur, ok := f.parallelPostState[k]; !ok {
							f.parallelPostState[k] = v.clone()
						} else {
							cur.mergeFrom(v)
						}
					}
					break
				}
			}
			if childFrame.parallelUncond {
				writebackState = childFrame.parallelSyncState
			} else {
				combined := cloneBindMap(childFrame.parallelSyncState)
				mergeBindMaps(combined, exitState)
				writebackState = combined
				writeReplace = false
			}
		}

		for k, v := range writebackState {
			if owned[k] {
				continue
			}
			if writeReplace {
				callerState[k] = v.clone()
			} else {
				cur, ok := callerState[k]
				if !ok {
					callerState[k] = v.clone()
				} else {
					cur.mergeFrom(v)
				}
			}
		}
		return childFrame.returnBinds
	}

	emitBinding = func(b *helperBind, useInBubble, useInPolling bool, state map[types.Object]*helperBind, frame *walkFrame, sync, ownCleanups, isSubtest bool, params map[int]*helperBind) {
		if b == nil {
			return
		}
		for h := range b.helpers {
			activeEdges[helperEdge{target: h, inBubble: useInBubble, inPolling: useInPolling}] = true
		}
		for _, re := range b.retEdges {
			activeEdges[helperEdge{
				target:    re.target,
				retLit:    re.retLit,
				inBubble:  re.inBubble || useInBubble,
				inPolling: re.inPolling || useInPolling,
			}] = true
		}
		singleSync := sync && len(b.lits) == 1 && b.onlyLits()
		if singleSync {
			walkLit(b.lits[0], state, params, useInBubble, useInPolling, true, frame, ownCleanups, isSubtest)
			return
		}
		if len(b.lits) == 0 {
			return
		}
		orig := cloneBindMap(state)
		for _, lit := range b.lits {
			branch := cloneBindMap(orig)
			walkLit(lit, branch, params, useInBubble, useInPolling, true, frame, ownCleanups, isSubtest)
			mergeBindMaps(state, branch)
		}
	}

	bindFromExpr := func(rhs ast.Expr, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling bool) *helperBind {
		rhsObj, rhsLit := extractDirectRef(rhs)
		switch {
		case rhsLit != nil:
			fresh := litEnvs[rhsLit] == nil
			if fresh {
				litEnvs[rhsLit] = cloneBindMap(state)
			} else {
				mergeBindMaps(litEnvs[rhsLit], state)
			}
			frame.createdLits = append(frame.createdLits, createdLitEntry{lit: rhsLit, fresh: fresh})
			return &helperBind{lits: []*ast.FuncLit{rhsLit}}
		case rhsObj != nil && helpers[rhsObj] != nil:
			return &helperBind{helpers: map[types.Object]bool{rhsObj: true}}
		case rhsObj != nil && localVars[rhsObj]:
			if cur := state[rhsObj]; cur != nil {
				return cur.clone()
			}
			if isKnownTestObj(rhsObj, frame) {
				return &helperBind{testTarget: rhsObj}
			}
			return &helperBind{unknown: true}
		case rhsObj != nil && isKnownTestObj(rhsObj, frame):
			return &helperBind{testTarget: rhsObj}
		default:
			if call, ok := ast.Unparen(rhs).(*ast.CallExpr); ok {
				retBinds := evalCall(call, state, frame, ctxInBubble, ctxInPolling, false)
				if len(retBinds) > 0 && retBinds[0] != nil {
					return retBinds[0].clone()
				}
				return &helperBind{unknown: true}
			}
			walkExpr(rhs, state, frame, ctxInBubble, ctxInPolling)
			return &helperBind{unknown: true}
		}
	}

	bindLitArgs := func(calledLits []*ast.FuncLit, args []ast.Expr, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling bool) map[int]*helperBind {
		var argBinds map[int]*helperBind
		for argIdx, arg := range args {
			if len(calledLits) == 0 || !isFuncTypeExpr(arg) {
				walkExpr(arg, state, frame, ctxInBubble, ctxInPolling)
				continue
			}
			allBound := true
			for _, lit := range calledLits {
				p := funcLitParamAt(lit, argIdx)
				if p == nil || !localVars[p] {
					allBound = false
					break
				}
			}
			if !allBound {
				walkExpr(arg, state, frame, ctxInBubble, ctxInPolling)
				continue
			}
			if argBinds == nil {
				argBinds = make(map[int]*helperBind, len(args))
			}
			argBinds[argIdx] = bindFromExpr(arg, state, frame, ctxInBubble, ctxInPolling)
		}
		return argBinds
	}

	assignPairs := func(lhsObjs []types.Object, rhsExprs []ast.Expr, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling bool) {
		if len(lhsObjs) == len(rhsExprs) {
			nextVals := make([]*helperBind, len(lhsObjs))
			for i, obj := range lhsObjs {
				if obj != nil && localVars[obj] {
					nextVals[i] = bindFromExpr(rhsExprs[i], state, frame, ctxInBubble, ctxInPolling)
				} else {
					walkExpr(rhsExprs[i], state, frame, ctxInBubble, ctxInPolling)
				}
			}
			for i, obj := range lhsObjs {
				if obj != nil && localVars[obj] {
					state[obj] = nextVals[i]
				}
			}
			return
		}
		if len(rhsExprs) == 1 {
			if call, ok := ast.Unparen(rhsExprs[0]).(*ast.CallExpr); ok {
				retBinds := evalCall(call, state, frame, ctxInBubble, ctxInPolling, false)
				for i, obj := range lhsObjs {
					if obj != nil && localVars[obj] {
						if i < len(retBinds) && retBinds[i] != nil {
							state[obj] = retBinds[i].clone()
						} else {
							state[obj] = &helperBind{unknown: true}
						}
					} else if i < len(retBinds) && retBinds[i] != nil {
						emitBinding(retBinds[i], ctxInBubble || inBubble(call), ctxInPolling, state, frame, false, false, false, nil)
					}
				}
				return
			}
		}
		for _, rhs := range rhsExprs {
			walkExpr(rhs, state, frame, ctxInBubble, ctxInPolling)
		}
		for _, obj := range lhsObjs {
			if obj != nil && localVars[obj] {
				state[obj] = &helperBind{unknown: true}
			}
		}
	}

	walkCaseClauses := func(clauses []ast.Stmt, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling, walkList bool, label string) bool {
		merged := map[types.Object]*helperBind{}
		hasDefault := false
		allTerminated := true
		lc := &loopCtx{label: label, isLoop: false}
		frame.loops = append(frame.loops, lc)
		prevBranch := frame.inBranch
		frame.inBranch = true
		var fallState map[types.Object]*helperBind
		for _, cc := range clauses {
			clause, ok := cc.(*ast.CaseClause)
			if !ok {
				continue
			}
			if walkList {
				for _, expr := range clause.List {
					walkExpr(expr, state, frame, ctxInBubble, ctxInPolling)
				}
			}
			if len(clause.List) == 0 {
				hasDefault = true
			}
			branch := cloneBindMap(state)
			if fallState != nil {
				mergeBindMaps(branch, fallState)
				fallState = nil
			}
			clauseTerm := false
			for _, st := range clause.Body {
				if walkStmt(st, branch, frame, ctxInBubble, ctxInPolling) {
					clauseTerm = true
					break
				}
			}
			if !clauseTerm && clauseEndsInFallthrough(clause.Body) {
				fallState = branch
				continue
			}
			if !clauseTerm {
				allTerminated = false
				mergeBindMaps(merged, branch)
			}
		}
		frame.inBranch = prevBranch
		frame.loops = frame.loops[:len(frame.loops)-1]
		for _, bs := range lc.breakStates {
			allTerminated = false
			mergeBindMaps(merged, bs)
		}
		if fallState != nil {
			allTerminated = false
			mergeBindMaps(merged, fallState)
		}
		if !hasDefault {
			allTerminated = false
			mergeBindMaps(merged, state)
		}
		if allTerminated {
			return true
		}
		clear(state)
		mergeBindMaps(state, merged)
		return false
	}

	walkBlock = func(blk *ast.BlockStmt, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling bool) bool {
		if blk == nil {
			return false
		}
		for _, stmt := range blk.List {
			if walkStmt(stmt, state, frame, ctxInBubble, ctxInPolling) {
				return true
			}
		}
		return false
	}

	walkStmt = func(stmt ast.Stmt, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling bool) bool {
		return walkStmtWithLabel(stmt, state, frame, ctxInBubble, ctxInPolling, "")
	}

	walkStmtWithLabel = func(stmt ast.Stmt, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling bool, label string) bool {
		if stmt == nil {
			return false
		}
		switch s := stmt.(type) {
		case *ast.BlockStmt:
			return walkBlock(s, state, frame, ctxInBubble, ctxInPolling)
		case *ast.LabeledStmt:
			return walkStmtWithLabel(s.Stmt, state, frame, ctxInBubble, ctxInPolling, s.Label.Name)
		case *ast.ExprStmt:
			walkExpr(s.X, state, frame, ctxInBubble, ctxInPolling)
		case *ast.GoStmt:
			asyncState := cloneBindMap(state)
			prevBranch := frame.inBranch
			frame.inBranch = true
			walkExpr(s.Call, asyncState, frame, ctxInBubble, ctxInPolling)
			frame.inBranch = prevBranch
			mergeBindMaps(state, asyncState)
		case *ast.DeferStmt:
			call := s.Call
			callInBubble := ctxInBubble || inBubble(call)
			isBubbleCall := astutil.IsPackageFunc(pass, call, "testing/synctest", "Test", "Run")
			isPollingCall := astutil.IsTestifyFunc(pass, call, astutil.TestifyPollingFuncs...)
			calleeBind := bindFromExpr(call.Fun, state, frame, ctxInBubble, ctxInPolling)
			var calledLits []*ast.FuncLit
			if calleeBind.onlyLits() {
				calledLits = calleeBind.lits
			}
			var argBinds map[int]*helperBind
			if isBubbleCall || isPollingCall {
				for _, arg := range call.Args {
					if isFuncTypeExpr(arg) {
						argBind := bindFromExpr(arg, state, frame, ctxInBubble, ctxInPolling)
						enqueueCall(&frame.defers, queuedCall{
							callee:      argBind,
							inBubble:    ctxInBubble || inBubble(arg) || isBubbleCall,
							inPolling:   ctxInPolling || isPollingCall,
							conditional: frame.inBranch || len(frame.exitStates) > 0 || !isBubbleCall,
						})
						continue
					}
					walkExpr(arg, state, frame, ctxInBubble, ctxInPolling)
				}
			} else {
				argBinds = bindLitArgs(calledLits, call.Args, state, frame, ctxInBubble, ctxInPolling)
			}
			enqueueCall(&frame.defers, queuedCall{
				callee:      calleeBind,
				args:        argBinds,
				inBubble:    callInBubble,
				inPolling:   ctxInPolling,
				conditional: frame.inBranch || len(frame.exitStates) > 0,
			})
		case *ast.BranchStmt:
			switch s.Tok {
			case token.BREAK:
				targetLabel := ""
				if s.Label != nil {
					targetLabel = s.Label.Name
				}
				for _, lc := range slices.Backward(frame.loops) {
					if targetLabel == "" || lc.label == targetLabel {
						lc.breakStates = append(lc.breakStates, cloneBindMap(state))
						break
					}
				}
				return true
			case token.CONTINUE:
				targetLabel := ""
				if s.Label != nil {
					targetLabel = s.Label.Name
				}
				for _, lc := range slices.Backward(frame.loops) {
					if lc.isLoop && (targetLabel == "" || lc.label == targetLabel) {
						lc.continueStates = append(lc.continueStates, cloneBindMap(state))
						break
					}
				}
				return true
			default:
			}
		case *ast.SendStmt:
			walkExpr(s.Chan, state, frame, ctxInBubble, ctxInPolling)
			walkExpr(s.Value, state, frame, ctxInBubble, ctxInPolling)
		case *ast.IncDecStmt:
			walkExpr(s.X, state, frame, ctxInBubble, ctxInPolling)
		case *ast.ReturnStmt:
			var resBinds []*helperBind
			if len(s.Results) == 1 {
				if call, ok := ast.Unparen(s.Results[0]).(*ast.CallExpr); ok {
					if tv, ok := pass.TypesInfo.Types[s.Results[0]]; ok && tv.Type != nil {
						if tup, isTup := tv.Type.(*types.Tuple); isTup && tup.Len() > 1 {
							resBinds = evalCall(call, state, frame, ctxInBubble, ctxInPolling, false)
							mergeReturnBinds(&frame.returnBinds, resBinds)
							frame.exitStates = append(frame.exitStates, cloneBindMap(state))
							return true
						}
					}
				}
			}
			for resIdx, res := range s.Results {
				if isFuncTypeExpr(res) {
					rb := bindFromExpr(res, state, frame, ctxInBubble, ctxInPolling)
					for len(resBinds) <= resIdx {
						resBinds = append(resBinds, nil)
					}
					resBinds[resIdx] = rb
				} else {
					walkExpr(res, state, frame, ctxInBubble, ctxInPolling)
				}
			}
			mergeReturnBinds(&frame.returnBinds, resBinds)
			frame.exitStates = append(frame.exitStates, cloneBindMap(state))
			return true
		case *ast.AssignStmt:
			if s.Tok != token.DEFINE && s.Tok != token.ASSIGN {
				for _, lhs := range s.Lhs {
					walkExpr(lhs, state, frame, ctxInBubble, ctxInPolling)
				}
				for _, rhs := range s.Rhs {
					walkExpr(rhs, state, frame, ctxInBubble, ctxInPolling)
				}
				return false
			}
			lhsObjs := make([]types.Object, len(s.Lhs))
			for i, lhs := range s.Lhs {
				if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && id.Name != "_" {
					lhsObjs[i] = pass.TypesInfo.ObjectOf(id)
				} else {
					walkExpr(lhs, state, frame, ctxInBubble, ctxInPolling)
				}
			}
			assignPairs(lhsObjs, s.Rhs, state, frame, ctxInBubble, ctxInPolling)
		case *ast.DeclStmt:
			gen, ok := s.Decl.(*ast.GenDecl)
			if !ok {
				return false
			}
			for _, spec := range gen.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				lhsObjs := make([]types.Object, len(vs.Names))
				for i, id := range vs.Names {
					if id.Name != "_" {
						lhsObjs[i] = pass.TypesInfo.Defs[id]
					}
				}
				if len(vs.Values) == 0 {
					for _, obj := range lhsObjs {
						if obj != nil && localVars[obj] {
							state[obj] = &helperBind{unknown: true}
						}
					}
					continue
				}
				assignPairs(lhsObjs, vs.Values, state, frame, ctxInBubble, ctxInPolling)
			}
		case *ast.IfStmt:
			walkStmt(s.Init, state, frame, ctxInBubble, ctxInPolling)
			walkExpr(s.Cond, state, frame, ctxInBubble, ctxInPolling)
			prevBranch := frame.inBranch
			frame.inBranch = true
			thenState := cloneBindMap(state)
			thenTerm := walkBlock(s.Body, thenState, frame, ctxInBubble, ctxInPolling)
			elseState := cloneBindMap(state)
			elseTerm := walkStmt(s.Else, elseState, frame, ctxInBubble, ctxInPolling)
			frame.inBranch = prevBranch
			if thenTerm && elseTerm {
				return true
			}
			clear(state)
			if !thenTerm {
				mergeBindMaps(state, thenState)
			}
			if !elseTerm {
				mergeBindMaps(state, elseState)
			}
		case *ast.SwitchStmt:
			walkStmt(s.Init, state, frame, ctxInBubble, ctxInPolling)
			walkExpr(s.Tag, state, frame, ctxInBubble, ctxInPolling)
			return walkCaseClauses(s.Body.List, state, frame, ctxInBubble, ctxInPolling, true, label)
		case *ast.TypeSwitchStmt:
			walkStmt(s.Init, state, frame, ctxInBubble, ctxInPolling)
			walkStmt(s.Assign, state, frame, ctxInBubble, ctxInPolling)
			return walkCaseClauses(s.Body.List, state, frame, ctxInBubble, ctxInPolling, false, label)
		case *ast.SelectStmt:
			merged := map[types.Object]*helperBind{}
			allTerm := len(s.Body.List) > 0
			lc := &loopCtx{label: label, isLoop: false}
			frame.loops = append(frame.loops, lc)
			prevBranch := frame.inBranch
			frame.inBranch = true
			for _, cc := range s.Body.List {
				clause, ok := cc.(*ast.CommClause)
				if !ok {
					continue
				}
				branch := cloneBindMap(state)
				walkStmt(clause.Comm, branch, frame, ctxInBubble, ctxInPolling)
				clauseTerm := false
				for _, st := range clause.Body {
					if walkStmt(st, branch, frame, ctxInBubble, ctxInPolling) {
						clauseTerm = true
						break
					}
				}
				if !clauseTerm {
					allTerm = false
					mergeBindMaps(merged, branch)
				}
			}
			frame.inBranch = prevBranch
			frame.loops = frame.loops[:len(frame.loops)-1]
			for _, bs := range lc.breakStates {
				allTerm = false
				mergeBindMaps(merged, bs)
			}
			if allTerm {
				return true
			}
			if len(s.Body.List) > 0 {
				clear(state)
				mergeBindMaps(state, merged)
			}
		case *ast.ForStmt:
			walkStmt(s.Init, state, frame, ctxInBubble, ctxInPolling)
			lc := &loopCtx{label: label, isLoop: true}
			frame.loops = append(frame.loops, lc)
			prevBranch := frame.inBranch
			frame.inBranch = true
			for {
				lc.continueStates = nil
				iterState := cloneBindMap(state)
				walkExpr(s.Cond, iterState, frame, ctxInBubble, ctxInPolling)
				bodyTerm := walkBlock(s.Body, iterState, frame, ctxInBubble, ctxInPolling)
				if bodyTerm && len(lc.continueStates) == 0 {
					break
				}
				postState := map[types.Object]*helperBind{}
				if !bodyTerm {
					mergeBindMaps(postState, iterState)
				}
				for _, cs := range lc.continueStates {
					mergeBindMaps(postState, cs)
				}
				walkStmt(s.Post, postState, frame, ctxInBubble, ctxInPolling)
				if !mergeBindMaps(state, postState) {
					break
				}
			}
			frame.inBranch = prevBranch
			frame.loops = frame.loops[:len(frame.loops)-1]
			if s.Cond == nil && len(lc.breakStates) > 0 {
				clear(state)
			}
			for _, bs := range lc.breakStates {
				mergeBindMaps(state, bs)
			}
		case *ast.RangeStmt:
			walkExpr(s.X, state, frame, ctxInBubble, ctxInPolling)
			lc := &loopCtx{label: label, isLoop: true}
			frame.loops = append(frame.loops, lc)
			prevBranch := frame.inBranch
			frame.inBranch = true
			for {
				lc.continueStates = nil
				iterState := cloneBindMap(state)
				for _, expr := range []ast.Expr{s.Key, s.Value} {
					if expr == nil {
						continue
					}
					if id, ok := ast.Unparen(expr).(*ast.Ident); ok && id.Name != "_" {
						if obj := pass.TypesInfo.ObjectOf(id); obj != nil && localVars[obj] {
							iterState[obj] = &helperBind{unknown: true}
						}
					} else {
						walkExpr(expr, iterState, frame, ctxInBubble, ctxInPolling)
					}
				}
				bodyTerm := walkBlock(s.Body, iterState, frame, ctxInBubble, ctxInPolling)
				if bodyTerm && len(lc.continueStates) == 0 {
					break
				}
				nextState := map[types.Object]*helperBind{}
				if !bodyTerm {
					mergeBindMaps(nextState, iterState)
				}
				for _, cs := range lc.continueStates {
					mergeBindMaps(nextState, cs)
				}
				if !mergeBindMaps(state, nextState) {
					break
				}
			}
			frame.inBranch = prevBranch
			frame.loops = frame.loops[:len(frame.loops)-1]
			for _, bs := range lc.breakStates {
				mergeBindMaps(state, bs)
			}
		}
		return false
	}

	evalCall = func(e *ast.CallExpr, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling, emitReturn bool) []*helperBind {
		isBubbleCall := astutil.IsPackageFunc(pass, e, "testing/synctest", "Test", "Run")
		isPollingCall := astutil.IsTestifyFunc(pass, e, astutil.TestifyPollingFuncs...)
		isCleanupCall := isTestingMethod(pass, e, "Cleanup")
		isSubtestCall := isTestingMethod(pass, e, "Run")
		if isTestingMethod(pass, e, "Parallel") {
			if recv, _ := testingCallReceiver(pass, e); recv != nil {
				if sf := resolveTestFrame(recv, state, frame); sf != nil && sf.isSubtest {
					if sf.parallelSyncState == nil {
						sf.parallelSyncState = map[types.Object]*helperBind{}
					}
					mergeBindMaps(sf.parallelSyncState, state)
					sf.calledParallel = true
					if !inBranchTo(frame, sf) {
						sf.parallelUncond = true
					}
				}
			}
		}

		// Check for direct call to a local closure (inline or local var holding only known closures).
		var calledLits []*ast.FuncLit
		var localCalleeBind *helperBind
		switch fun := ast.Unparen(e.Fun).(type) {
		case *ast.FuncLit:
			calledLits = []*ast.FuncLit{fun}
		case *ast.Ident:
			if obj := pass.TypesInfo.Uses[fun]; obj != nil && localVars[obj] {
				if b := state[obj]; b != nil {
					if b.onlyLits() {
						calledLits = b.lits
					} else if len(b.helpers) > 0 || len(b.lits) > 0 || len(b.retEdges) > 0 {
						localCalleeBind = b
					}
				}
			}
		}
		if len(calledLits) > 0 {
			argBinds := bindLitArgs(calledLits, e.Args, state, frame, ctxInBubble, ctxInPolling)
			callInBubble := ctxInBubble || inBubble(e)
			var retBinds []*helperBind
			if len(calledLits) == 1 {
				retBinds = walkLit(calledLits[0], state, argBinds, callInBubble, ctxInPolling, true, frame, false, false)
			} else {
				orig := cloneBindMap(state)
				merged := map[types.Object]*helperBind{}
				for _, lit := range calledLits {
					branch := cloneBindMap(orig)
					litRet := walkLit(lit, branch, argBinds, callInBubble, ctxInPolling, true, frame, false, false)
					mergeReturnBinds(&retBinds, litRet)
					mergeBindMaps(merged, branch)
				}
				clear(state)
				mergeBindMaps(state, merged)
			}
			if emitReturn {
				emitAll(retBinds, callInBubble, ctxInPolling, state, frame)
			}
			return retBinds
		}

		// Direct or local-alias call to package-local helper(s): record their
		// execution edges now and merge their returned-function summaries.
		var helperTargets []types.Object
		if funObj, _ := extractDirectRef(e.Fun); funObj != nil && helpers[funObj] != nil {
			helperTargets = []types.Object{funObj}
		} else if localCalleeBind != nil && len(localCalleeBind.helpers) > 0 {
			for h := range localCalleeBind.helpers {
				helperTargets = append(helperTargets, h)
			}
		}
		if len(helperTargets) > 0 {
			callInBubble := ctxInBubble || inBubble(e)
			for _, arg := range e.Args {
				walkExpr(arg, state, frame, ctxInBubble, ctxInPolling)
			}
			var retBinds []*helperBind
			for _, h := range helperTargets {
				activeEdges[helperEdge{target: h, inBubble: callInBubble, inPolling: ctxInPolling}] = true
				for i, edges := range helperReturns[h] {
					if len(edges) > 0 {
						slot := make([]*helperBind, i+1)
						slot[i] = &helperBind{retEdges: slices.Clone(edges)}
						mergeReturnBinds(&retBinds, slot)
					}
				}
			}
			if localCalleeBind != nil {
				for _, re := range localCalleeBind.retEdges {
					activeEdges[helperEdge{
						target:    re.target,
						retLit:    re.retLit,
						inBubble:  re.inBubble || callInBubble,
						inPolling: re.inPolling || ctxInPolling,
					}] = true
				}
				if len(localCalleeBind.lits) > 0 {
					orig := cloneBindMap(state)
					for _, lit := range localCalleeBind.lits {
						branch := cloneBindMap(orig)
						litRet := walkLit(lit, branch, nil, callInBubble, ctxInPolling, true, frame, false, false)
						mergeReturnBinds(&retBinds, litRet)
						mergeBindMaps(state, branch)
					}
				}
			}
			if emitReturn {
				emitAll(retBinds, callInBubble, ctxInPolling, state, frame)
			}
			return retBinds
		}

		var cleanupRecv ast.Expr
		var cleanupArgIdx int
		if isCleanupCall {
			cleanupRecv, cleanupArgIdx = testingCallReceiver(pass, e)
		}
		walkExpr(e.Fun, state, frame, ctxInBubble, ctxInPolling)
		for argIdx, arg := range e.Args {
			if isCleanupCall && argIdx == cleanupArgIdx && isFuncTypeExpr(arg) {
				cbBind := bindFromExpr(arg, state, frame, ctxInBubble, ctxInPolling)
				owner := resolveTestFrame(cleanupRecv, state, frame)
				targetQueue := frame.cleanups
				cond := frame.inBranch || len(frame.exitStates) > 0
				if owner != nil {
					targetQueue = owner.cleanups
					cond = inBranchTo(frame, owner)
				}
				enqueueCall(targetQueue, queuedCall{
					callee:      cbBind,
					inBubble:    ctxInBubble || inBubble(arg),
					inPolling:   ctxInPolling,
					conditional: cond,
				})
				continue
			}
			if (isBubbleCall || isPollingCall || isSubtestCall) && isFuncTypeExpr(arg) {
				argBind := bindFromExpr(arg, state, frame, ctxInBubble, ctxInPolling)
				argInBubble := ctxInBubble || inBubble(arg) || isBubbleCall
				argInPolling := ctxInPolling || isPollingCall
				emitBinding(argBind, argInBubble, argInPolling, state, frame, isBubbleCall || isSubtestCall, isBubbleCall || isSubtestCall, isSubtestCall, nil)
				continue
			}
			walkExpr(arg, state, frame, ctxInBubble, ctxInPolling)
		}
		return nil
	}

	walkExpr = func(expr ast.Expr, state map[types.Object]*helperBind, frame *walkFrame, ctxInBubble, ctxInPolling bool) {
		if expr == nil {
			return
		}
		switch e := expr.(type) {
		case *ast.ParenExpr:
			walkExpr(e.X, state, frame, ctxInBubble, ctxInPolling)
		case *ast.Ident:
			obj := pass.TypesInfo.Uses[e]
			if obj == nil {
				return
			}
			useInBubble := ctxInBubble || inBubble(e)
			if helpers[obj] != nil {
				activeEdges[helperEdge{target: obj, inBubble: useInBubble, inPolling: ctxInPolling}] = true
				return
			}
			if localVars[obj] {
				emitBinding(state[obj], useInBubble, ctxInPolling, state, frame, false, false, false, nil)
			}
		case *ast.SelectorExpr:
			if obj := pass.TypesInfo.Uses[e.Sel]; obj != nil && helpers[obj] != nil {
				activeEdges[helperEdge{target: obj, inBubble: ctxInBubble || inBubble(e.Sel), inPolling: ctxInPolling}] = true
				return
			}
			walkExpr(e.X, state, frame, ctxInBubble, ctxInPolling)
		case *ast.FuncLit:
			useInBubble := ctxInBubble || inBubble(e)
			retBinds := walkLit(e, state, nil, useInBubble, ctxInPolling, false, frame, false, false)
			emitAll(retBinds, useInBubble, ctxInPolling, state, frame)
		case *ast.CallExpr:
			evalCall(e, state, frame, ctxInBubble, ctxInPolling, true)
		case *ast.BinaryExpr:
			walkExpr(e.X, state, frame, ctxInBubble, ctxInPolling)
			walkExpr(e.Y, state, frame, ctxInBubble, ctxInPolling)
		case *ast.UnaryExpr:
			walkExpr(e.X, state, frame, ctxInBubble, ctxInPolling)
		case *ast.StarExpr:
			walkExpr(e.X, state, frame, ctxInBubble, ctxInPolling)
		case *ast.IndexExpr:
			walkExpr(e.X, state, frame, ctxInBubble, ctxInPolling)
			walkExpr(e.Index, state, frame, ctxInBubble, ctxInPolling)
		case *ast.IndexListExpr:
			walkExpr(e.X, state, frame, ctxInBubble, ctxInPolling)
			for _, idx := range e.Indices {
				walkExpr(idx, state, frame, ctxInBubble, ctxInPolling)
			}
		case *ast.SliceExpr:
			walkExpr(e.X, state, frame, ctxInBubble, ctxInPolling)
			walkExpr(e.Low, state, frame, ctxInBubble, ctxInPolling)
			walkExpr(e.High, state, frame, ctxInBubble, ctxInPolling)
			walkExpr(e.Max, state, frame, ctxInBubble, ctxInPolling)
		case *ast.TypeAssertExpr:
			walkExpr(e.X, state, frame, ctxInBubble, ctxInPolling)
		case *ast.CompositeLit:
			for _, elt := range e.Elts {
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					walkExpr(kv.Key, state, frame, ctxInBubble, ctxInPolling)
					walkExpr(kv.Value, state, frame, ctxInBubble, ctxInPolling)
				} else {
					walkExpr(elt, state, frame, ctxInBubble, ctxInPolling)
				}
			}
		}
	}

	rootCleanups := make([]queuedCall, 0)
	rootFrame := &walkFrame{
		testObj:     rootTestObj,
		ownCleanups: true,
		cleanups:    &rootCleanups,
	}
	exitState := runBody(body, map[types.Object]*helperBind{}, rootFrame, false, false, true)
	refreshCreatedLits(rootFrame.createdLits, exitState, nil)

	var returnEdges [][]helperEdge
	if len(rootFrame.returnBinds) > 0 {
		returnEdges = make([][]helperEdge, len(rootFrame.returnBinds))
		for i, rb := range rootFrame.returnBinds {
			if rb == nil {
				continue
			}
			retEdgeSet := map[helperEdge]bool{}
			activeEdges = retEdgeSet
			for _, lit := range rb.lits {
				retEdgeSet[helperEdge{retLit: lit}] = true
			}
			retCleanups := make([]queuedCall, 0)
			retFrame := &walkFrame{ownCleanups: true, cleanups: &retCleanups}
			emitBinding(rb, false, false, cloneBindMap(exitState), retFrame, false, false, false, nil)
			drainQueuedCalls(&retFrame.defers, exitState, retFrame)
			drainQueuedCalls(retFrame.cleanups, exitState, retFrame)
			if len(retEdgeSet) > 0 {
				slot := make([]helperEdge, 0, len(retEdgeSet))
				for e := range retEdgeSet {
					slot = append(slot, e)
				}
				returnEdges[i] = slot
			}
		}
		activeEdges = edgeSet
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
	testTarget types.Object
}

type deferredClosure struct {
	lits        []*ast.FuncLit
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

type invScope struct {
	testObj           types.Object
	isSubtest         bool
	conditional       bool
	parallelUncond    bool
	parallelSyncState *wallState
	parallelPostState *wallState
	postWritten       map[types.Object]bool
	deferred          []deferredClosure
	cleanups          []deferredClosure
	returnState       *wallState
	hasReturn         bool
	gotoStates        map[string]*wallState
	uncalledClosures  []uncalledClosure
}

func newInvScope(testObj types.Object, isSubtest, conditional bool) *invScope {
	return &invScope{
		testObj:     testObj,
		isSubtest:   isSubtest,
		conditional: conditional,
		returnState: newWallState(),
		gotoStates:  map[string]*wallState{},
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
	inUncalled         bool
	draining           bool
	drainChain         []*ast.FuncLit
	simScopeFloor      int
	branchDepth        int
	pollingDepth       int
	stack              []ast.Node
	targets            []*controlTarget
	scopes             []*invScope
	invokedClosures    map[*ast.FuncLit]bool
	activeClosures     map[*ast.FuncLit]bool
	uncalledQueued     map[*ast.FuncLit]bool
	exemptReturnedLits map[*ast.FuncLit]bool
	bubbleReturnedLits map[*ast.FuncLit]bool
}

type testSignals struct {
	hasEnvSkip      bool
	scaleEnvSkipPos token.Pos
	hasTimedMeasure bool
}

func checkTestFunc(pass *analysis.Pass, fn *ast.FuncDecl, inBubble func(ast.Node) bool) testSignals {
	fc := &funcChecker{
		pass:              pass,
		fnBody:            fn.Body,
		inBubble:          inBubble,
		origins:           collectFuncOrigins(pass, fn.Body),
		reportedSQLConsts: map[*types.Const]bool{},
		reportedPos:       map[token.Pos]bool{},
		reporting:         true,
		invokedClosures:   map[*ast.FuncLit]bool{},
		activeClosures:    map[*ast.FuncLit]bool{},
		uncalledQueued:    map[*ast.FuncLit]bool{},
	}
	state := newWallState()
	scope := newInvScope(testingParamObj(pass, fn.Type.Params), false, false)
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
	}
	if timingExempt {
		fc.pollingDepth = 1
	}
	state := newWallState()
	scope := newInvScope(testingParamObj(pass, fn.Type.Params), false, false)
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
			if d.conditional {
				defState := st.clone()
				fc.branchDepth++
				fc.invokeClosureSet(pending, d.stack, defState, false, false, d.args)
				fc.branchDepth--
				st.mergeFrom(defState)
			} else {
				fc.invokeClosureSet(pending, d.stack, st, false, false, d.args)
			}
		}
		fc.drainChain = savedChain
		fc.draining = savedDraining
	}
	runQueued(&scope.deferred, exitState)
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
		testAliases:  map[types.Object]types.Object{},
	}
}

func (w *wallState) clone() *wallState {
	cl := make(map[types.Object][]*ast.FuncLit, len(w.closures))
	for k, v := range w.closures {
		cl[k] = slices.Clone(v)
	}
	return &wallState{
		wallTime:     maps.Clone(w.wallTime),
		wallDur:      maps.Clone(w.wallDur),
		envVars:      maps.Clone(w.envVars),
		scaleEnvVars: maps.Clone(w.scaleEnvVars),
		closures:     cl,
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
					fc.walkExpr(val, state)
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
		for _, rhs := range s.Rhs {
			fc.walkExpr(rhs, state)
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
		for _, res := range s.Results {
			fc.walkExpr(res, state)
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
		savedFloor := fc.simScopeFloor
		fc.reporting = false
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

func (fc *funcChecker) enqueue(queue *[]deferredClosure, lits []*ast.FuncLit, conditional bool, args []argOrigin) {
	*queue = append(*queue, deferredClosure{
		lits:        lits,
		stack:       slices.Clone(fc.stack),
		conditional: conditional,
		chain:       slices.Clone(fc.drainChain),
		args:        args,
	})
	if fc.reporting {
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
	lits := fc.resolveClosures(call.Fun, state)
	if len(lits) == 0 {
		fc.walkExpr(call.Fun, state)
	}
	argOrigins := fc.walkAndCaptureArgs(call.Args, state)
	if len(lits) > 0 {
		if isDefer {
			// Do not register defers from fixed-point loop simulation passes onto
			// an outer invocation's committed defer stack.
			if len(fc.scopes) > 0 && (fc.reporting || len(fc.scopes) > fc.simScopeFloor) {
				sc := fc.scopes[len(fc.scopes)-1]
				fc.enqueue(&sc.deferred, lits, fc.branchDepth > 0, argOrigins)
			}
		} else {
			// A goroutine runs asynchronously: union any wall-clock origins it can
			// write to captured variables without letting async overwrites clear
			// existing origins in the caller.
			asyncState := state.clone()
			fc.invokeClosureSet(lits, fc.stack, asyncState, false, false, argOrigins)
			state.mergeFrom(asyncState)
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
	}
	return nil
}

func (fc *funcChecker) invokeClosureSet(lits []*ast.FuncLit, callStack []ast.Node, state *wallState, ownTestScope, isSubtest bool, callArgs []argOrigin) {
	if len(lits) == 0 {
		return
	}
	// Initialize merged directly from lits[0] so nilaway proves merged is non-nil.
	merged := state.clone()
	fc.invokeClosure(lits[0], callStack, merged, ownTestScope, isSubtest, callArgs)
	for _, lit := range lits[1:] {
		branch := state.clone()
		fc.invokeClosure(lit, callStack, branch, ownTestScope, isSubtest, callArgs)
		merged = mergeBranches(merged, branch)
	}
	state.setFrom(merged)
}

func (fc *funcChecker) invokeClosure(lit *ast.FuncLit, callStack []ast.Node, state *wallState, ownTestScope, isSubtest bool, callArgs []argOrigin) {
	if lit == nil || fc.activeClosures[lit] {
		return
	}
	fc.activeClosures[lit] = true
	if fc.reporting {
		fc.invokedClosures[lit] = true
	}
	callerCond := fc.branchDepth > 0 || (len(fc.scopes) > 0 && fc.scopes[len(fc.scopes)-1].conditional)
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
	scope := newInvScope(testObj, isSubtest, callerCond)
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
	if fc.draining {
		fc.drainChain = fc.drainChain[:len(fc.drainChain)-1]
	}
	fc.scopes = fc.scopes[:len(fc.scopes)-1]

	fc.branchDepth = savedBranchDepth
	fc.targets = savedTargets
	fc.stack = savedStack
	delete(fc.activeClosures, lit)
	state.setFrom(exitState)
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

func (fc *funcChecker) walkExpr(expr ast.Expr, state *wallState) {
	if expr == nil {
		return
	}
	parent := parentNode(fc.stack)
	fc.push(expr)

	switch e := expr.(type) {
	case *ast.CallExpr:
		checkMemProbe(fc.pass, e, fc.inBubble(e), fc.reportf)
		if !fc.inBubble(e) {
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
				}
			}
		}

		if funLit, ok := ast.Unparen(e.Fun).(*ast.FuncLit); ok {
			argOrigins := fc.walkAndCaptureArgs(e.Args, state)
			fc.invokeClosure(funLit, fc.stack, state, false, false, argOrigins)
		} else {
			fc.walkExpr(e.Fun, state)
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
					if argLits := fc.resolveClosures(arg, state); len(argLits) > 0 {
						switch {
						case isPollingCallbackCall:
							fc.pollingDepth++
							pollState := state.clone()
							fc.invokeClosureSet(argLits, fc.stack, pollState, false, false, nil)
							fc.pollingDepth--
							state.mergeFrom(pollState)
						case isCleanupCall:
							if cleanupRecv != nil {
								targetScope, targetIdx, resolved := fc.findTestScope(cleanupRecv, state, false)
								if targetScope != nil {
									if fc.reporting || targetIdx >= fc.simScopeFloor {
										fc.enqueue(&targetScope.cleanups, argLits, fc.isConditionalTo(targetIdx) || !resolved, nil)
									}
									continue
								}
							}
							// Unresolved cleanup receiver: still walk the callback so
							// diagnostics inside it are reported.
							fc.walkExpr(arg, state)
						default:
							fc.invokeClosureSet(argLits, fc.stack, state, isSubtestCall || isBubbleCall, isSubtestCall, nil)
						}
						continue
					}
				}
				fc.walkExpr(arg, state)
				if argOrigins != nil {
					argOrigins[argIdx] = fc.captureArgOrigin(arg, state)
				}
			}
			if len(calledLits) > 0 {
				fc.invokeClosureSet(calledLits, fc.stack, state, false, false, argOrigins)
			}
		}

	case *ast.BinaryExpr:
		if !fc.inBubble(e) && isOrderOp(e.Op) && (fc.isWallDur(e.X, state) || fc.isWallDur(e.Y, state)) {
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
		if fc.reporting && !fc.uncalledQueued[e] && len(fc.scopes) > 0 {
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
	for _, obj := range objs {
		if obj == nil {
			continue
		}
		if _, had := state.closures[obj]; had {
			state.closures[obj] = []*ast.FuncLit{nil}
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
		testTarget: fc.resolveTestObj(arg, state),
	}
}

func (fc *funcChecker) walkAndCaptureArgs(args []ast.Expr, state *wallState) []argOrigin {
	origins := make([]argOrigin, len(args))
	for i, arg := range args {
		fc.walkExpr(arg, state)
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
