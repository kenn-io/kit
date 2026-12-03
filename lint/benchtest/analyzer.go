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

	"go.kenn.io/kit/lint/internal/bubble"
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
	recursiveSeedRE  = regexp.MustCompile(`(?i)(?:values\s*\(\s*|select\s+)(\d+)\s*(?:,|\)|$)`)
	recursiveWhereRE = regexp.MustCompile(`(?i)\bwhere\b[^;)]*?(<=|<)\s*(\d+)`)
	recursiveLimitRE = regexp.MustCompile(`(?i)\blimit\s+(\d+)`)
)

func run(pass *analysis.Pass) (any, error) {
	if !slices.ContainsFunc(pass.Files, func(f *ast.File) bool { return isTestFile(pass, f) }) {
		return nil, nil
	}
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	inBubble := bubble.Checker(pass, insp)

	insp.Preorder([]ast.Node{(*ast.FuncDecl)(nil)}, func(n ast.Node) {
		fn := n.(*ast.FuncDecl)
		if !isTestFile(pass, fn) || !isTestFunc(pass, fn) || fn.Body == nil {
			return
		}
		checkTestFunc(pass, fn, inBubble)
	})
	return nil, nil
}

func checkTestFunc(pass *analysis.Pass, fn *ast.FuncDecl, inBubble func(ast.Node) bool) {
	origins := collectFuncOrigins(pass, fn.Body)
	reportedSQLConsts := map[*types.Const]bool{}

	// Signals for Rule 3 (env-gated or timed scale/perf drills disguised as Test*).
	var hasEnvSkip, hasTimedMeasure bool

	// Track parent nodes while walking so we can detect polling loops and avoid
	// duplicate checks on sub-expressions of constant string concatenations.
	var stack []ast.Node
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		parent := parentNode(stack)
		stack = append(stack, n)

		switch node := n.(type) {
		case *ast.IfStmt:
			if origins.isEnvGatedSkip(node) {
				hasEnvSkip = true
			}

		case *ast.CallExpr:
			if !inBubble(node) && (isPackageFunc(pass, node, "time", "Since") || origins.isWallSubCall(node)) && !inPollingLoopExpr(pass, stack) {
				hasTimedMeasure = true
			}
			checkMemProbe(pass, node)
			if !inBubble(node) {
				checkTestifyDurationCompare(pass, node, origins)
			}

		case *ast.BinaryExpr:
			if !inBubble(node) && isOrderOp(node.Op) && (origins.isWallDur(node.X) || origins.isWallDur(node.Y)) {
				if !isPollingLoopCompare(pass, stack) {
					pass.Reportf(node.Pos(), "wall-clock duration comparison in Test function makes the test timing-dependent; move timing measurements to func Benchmark* or run under testing/synctest")
				}
			}

		case *ast.RangeStmt:
			if bound, ok := origins.resolveInt64(node.X); ok && bound >= largeLoopBound {
				if !isByteOrSizeLoop(pass, node.X, bound, node.Body) {
					pass.Reportf(node.Pos(), "large constant loop bound %d in Test function suggests seeding or benchmarking; use injectable small page/batch sizes in Test* or move to func Benchmark*", bound)
				}
			}

		case *ast.ForStmt:
			if boundExpr, iters, ok := constantForLoopIterations(pass, node, origins); ok && iters >= largeLoopBound {
				if !isByteOrSizeLoop(pass, boundExpr, iters, node.Body) {
					pass.Reportf(node.Pos(), "large constant loop bound %d in Test function suggests seeding or benchmarking; use injectable small page/batch sizes in Test* or move to func Benchmark*", iters)
				}
			}
		}

		// Rule 4b: SQL string literals / maximal constant string expressions.
		if expr, ok := n.(ast.Expr); ok {
			checkSQLGenerator(pass, fn.Body, expr, parent, reportedSQLConsts)
		}

		return true
	})

	// Rule 3: env-gated or timed scale/perf/stress/soak/drill Test* functions.
	if isScaleDrillName(fn.Name.Name) {
		switch {
		case hasEnvSkip:
			pass.Reportf(fn.Name.Pos(), "%s looks like an env-gated scale or performance drill in a Test function; move it to func Benchmark*", fn.Name.Name)
		case hasTimedMeasure:
			pass.Reportf(fn.Name.Pos(), "%s measures wall-clock duration in a scale or performance Test function; move it to func Benchmark*", fn.Name.Name)
		}
	}
}

// funcOrigins tracks intraprocedural origins inside a single func Test*:
//   - wallTime: variables derived from time.Now()
//   - wallDur: variables derived from time.Since or wall-clock time.Time.Sub
//   - envVars: variables derived from os.Getenv or os.LookupEnv
//   - singleInts: local variables assigned a single constant int and never mutated
//   - initInts: initial constant int for local variables that are only assigned
//     once at declaration (before any loop increments)
type funcOrigins struct {
	pass       *analysis.Pass
	wallTime   map[types.Object]bool
	wallDur    map[types.Object]bool
	envVars    map[types.Object]bool
	singleInts map[types.Object]int64
	initInts   map[types.Object]int64
}

func collectFuncOrigins(pass *analysis.Pass, body *ast.BlockStmt) *funcOrigins {
	o := &funcOrigins{
		pass:       pass,
		wallTime:   map[types.Object]bool{},
		wallDur:    map[types.Object]bool{},
		envVars:    map[types.Object]bool{},
		singleInts: map[types.Object]int64{},
		initInts:   map[types.Object]int64{},
	}

	type binding struct {
		obj types.Object
		rhs ast.Expr
	}
	var bindings []binding
	assignCount := map[types.Object]int{}
	mutated := map[types.Object]bool{}
	zeroInit := map[types.Object]bool{}
	firstConstInt := map[types.Object]int64{}
	hasFirstConst := map[types.Object]bool{}
	nonConstInit := map[types.Object]bool{}

	recordAssign := func(obj types.Object, rhs ast.Expr) {
		assignCount[obj]++
		if assignCount[obj] == 1 {
			if v, ok := constantInt64(pass, rhs); ok {
				firstConstInt[obj] = v
				hasFirstConst[obj] = true
			} else {
				nonConstInit[obj] = true
			}
		} else {
			nonConstInit[obj] = true
		}
	}

	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil {
			return false
		}
		switch node := n.(type) {
		case *ast.AssignStmt:
			if node.Tok != token.ASSIGN && node.Tok != token.DEFINE {
				for _, lhs := range node.Lhs {
					if id, ok := ast.Unparen(lhs).(*ast.Ident); ok {
						if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
							mutated[obj] = true
						}
					}
				}
				return true
			}
			// Handle two-return `v, ok := os.LookupEnv(...)` as well as 1:1 assignments.
			if len(node.Rhs) == 1 && len(node.Lhs) >= 1 {
				rhs := node.Rhs[0]
				if len(node.Lhs) == 1 {
					if id, ok := ast.Unparen(node.Lhs[0]).(*ast.Ident); ok && id.Name != "_" {
						if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
							bindings = append(bindings, binding{obj: obj, rhs: rhs})
							recordAssign(obj, rhs)
						}
					}
				} else {
					for _, lhs := range node.Lhs {
						if id, ok := ast.Unparen(lhs).(*ast.Ident); ok && id.Name != "_" {
							if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
								bindings = append(bindings, binding{obj: obj, rhs: rhs})
								nonConstInit[obj] = true
								assignCount[obj]++
							}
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
						bindings = append(bindings, binding{obj: obj, rhs: node.Rhs[i]})
						recordAssign(obj, node.Rhs[i])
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
						zeroInit[obj] = true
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
						bindings = append(bindings, binding{obj: obj, rhs: node.Values[i]})
						recordAssign(obj, node.Values[i])
					}
				}
			}
		case *ast.IncDecStmt:
			if id, ok := ast.Unparen(node.X).(*ast.Ident); ok {
				if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
					mutated[obj] = true
				}
			}
		case *ast.UnaryExpr:
			if node.Op == token.AND {
				if id, ok := ast.Unparen(node.X).(*ast.Ident); ok {
					if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
						mutated[obj] = true
					}
				}
			}
		}
		return true
	})

	for obj, val := range firstConstInt {
		if hasFirstConst[obj] && !nonConstInit[obj] {
			o.initInts[obj] = val
			if !mutated[obj] {
				o.singleInts[obj] = val
			}
		}
	}
	for obj := range zeroInit {
		if assignCount[obj] == 0 {
			o.initInts[obj] = 0
		}
	}

	// Fixed-point propagation for chains like start := time.Now(); elapsed := time.Since(start); avg := elapsed / 10.
	for {
		changed := false
		for _, b := range bindings {
			if !o.wallTime[b.obj] && o.isWallTime(b.rhs) {
				o.wallTime[b.obj] = true
				changed = true
			}
			if !o.wallDur[b.obj] && o.isWallDur(b.rhs) {
				o.wallDur[b.obj] = true
				changed = true
			}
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
			if isPackageFunc(o.pass, node, "os", "Getenv", "LookupEnv") {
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
	envCond := o.exprUsesEnv(stmt.Cond)
	if !envCond && stmt.Init != nil {
		ast.Inspect(stmt.Init, func(n ast.Node) bool {
			if envCond {
				return false
			}
			if call, ok := n.(*ast.CallExpr); ok && isPackageFunc(o.pass, call, "os", "Getenv", "LookupEnv") {
				envCond = true
				return false
			}
			return true
		})
	}
	if !envCond {
		return false
	}
	return blockHasSkip(o.pass, stmt.Body) || stmtHasSkip(o.pass, stmt.Else)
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

func stmtHasSkip(pass *analysis.Pass, stmt ast.Stmt) bool {
	if stmt == nil {
		return false
	}
	if blk, ok := stmt.(*ast.BlockStmt); ok {
		return blockHasSkip(pass, blk)
	}
	return false
}

func (o *funcOrigins) isWallTime(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return o.wallTime[o.pass.TypesInfo.ObjectOf(e)]
	case *ast.CallExpr:
		if isPackageFunc(o.pass, e, "time", "Now") {
			return true
		}
		if isTimeMethod(o.pass, e, "UTC", "Local", "In", "Add", "AddDate", "Round", "Truncate") {
			if recv := methodReceiver(o.pass, e); recv != nil {
				return o.isWallTime(recv)
			}
			if len(e.Args) > 0 {
				return o.isWallTime(e.Args[0])
			}
		}
	}
	return false
}

func (o *funcOrigins) isWallSubCall(call *ast.CallExpr) bool {
	if !isTimeMethod(o.pass, call, "Sub") {
		return false
	}
	recv := methodReceiver(o.pass, call)
	if recv == nil && len(call.Args) == 2 {
		return o.isWallTime(call.Args[0]) || o.isWallTime(call.Args[1])
	}
	return o.isWallTime(recv) || o.isWallTime(argAt(call, 0))
}

func (o *funcOrigins) isWallDur(expr ast.Expr) bool {
	if expr == nil {
		return false
	}
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return o.wallDur[o.pass.TypesInfo.ObjectOf(e)]
	case *ast.UnaryExpr:
		if e.Op == token.ADD || e.Op == token.SUB {
			return o.isWallDur(e.X)
		}
	case *ast.BinaryExpr:
		switch e.Op {
		case token.ADD, token.SUB, token.MUL, token.QUO, token.REM:
			return o.isWallDur(e.X) || o.isWallDur(e.Y)
		default:
		}
	case *ast.CallExpr:
		if isPackageFunc(o.pass, e, "time", "Since") {
			return true
		}
		if o.isWallSubCall(e) {
			return true
		}
		if isDurationMethod(o.pass, e, "Abs", "Round", "Truncate", "Seconds", "Milliseconds", "Microseconds", "Nanoseconds", "Minutes", "Hours") {
			if recv := methodReceiver(o.pass, e); recv != nil {
				return o.isWallDur(recv)
			}
			if len(e.Args) > 0 {
				return o.isWallDur(e.Args[0])
			}
		}
		// Numeric/duration conversion such as float64(elapsed) or time.Duration(x).
		if tv, ok := o.pass.TypesInfo.Types[e.Fun]; ok && tv.IsType() && len(e.Args) == 1 {
			return o.isWallDur(e.Args[0])
		}
	}
	return false
}

var testifyPollingFuncs = []string{
	"Eventually", "Eventuallyf",
	"EventuallyWithT", "EventuallyWithTf",
	"Never", "Neverf",
}

// isPollingLoopCompare reports whether the binary comparison at stack[len-1]
// is a polling loop condition: inside a ForStmt.Cond (`for time.Since(start) <
// timeout`), inside an `if` that exits an enclosing poll loop (not a counted
// for-loop or table-driven range loop), or inside a testify Eventually/Never
// polling callback.
func isPollingLoopCompare(pass *analysis.Pass, stack []ast.Node) bool {
	if len(stack) < 2 {
		return false
	}
	if inTestifyPollingCallback(pass, stack) {
		return true
	}
	cur := stack[len(stack)-1]
	// Walk upward through enclosing boolean/paren expressions to find the
	// statement that owns this condition.
	idx := len(stack) - 2
	for idx >= 0 {
		switch p := stack[idx].(type) {
		case *ast.ParenExpr, *ast.UnaryExpr, *ast.BinaryExpr:
			cur = p
			idx--
			continue
		case *ast.ForStmt:
			return p.Cond == cur
		case *ast.IfStmt:
			if p.Cond != cur {
				return false
			}
			if !bodyExitsLoop(pass, p.Body) {
				return false
			}
			return hasEnclosingPollLoop(stack[:idx])
		default:
			return false
		}
	}
	return false
}

// inPollingLoopExpr reports whether the expression at stack[len-1] sits inside
// a polling loop condition (ForStmt.Cond, a polling-loop timeout `if`, or a
// testify Eventually/Never callback).
func inPollingLoopExpr(pass *analysis.Pass, stack []ast.Node) bool {
	if inTestifyPollingCallback(pass, stack) {
		return true
	}
	for i := len(stack) - 2; i >= 0; i-- {
		switch p := stack[i].(type) {
		case *ast.ForStmt:
			return i+1 < len(stack) && p.Cond == stack[i+1]
		case *ast.IfStmt:
			if i+1 < len(stack) && p.Cond == stack[i+1] && bodyExitsLoop(pass, p.Body) && hasEnclosingPollLoop(stack[:i]) {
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
			if ok && isTestifyFunc(pass, call, testifyPollingFuncs...) {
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
	return isPackageFunc(pass, call, "github.com/stretchr/testify/require", "Fail", "Failf", "FailNow", "FailNowf")
}

// hasEnclosingPollLoop reports whether ancestors contains an enclosing
// uncounted *ast.ForStmt (`for { ... }` or `for cond { ... }`, with no Init or
// Post), crossing no FuncLit or RangeStmt boundary. Counted loops (`for i := 0;
// i < N; i++`) and table-driven range loops return false.
func hasEnclosingPollLoop(ancestors []ast.Node) bool {
	for _, ancestor := range slices.Backward(ancestors) {
		switch loop := ancestor.(type) {
		case *ast.ForStmt:
			return loop.Init == nil && loop.Post == nil
		case *ast.RangeStmt, *ast.FuncLit:
			return false
		}
	}
	return false
}

var testifyOrderFuncs = []string{
	"Less", "Lessf",
	"LessOrEqual", "LessOrEqualf",
	"Greater", "Greaterf",
	"GreaterOrEqual", "GreaterOrEqualf",
}

func checkTestifyDurationCompare(pass *analysis.Pass, call *ast.CallExpr, origins *funcOrigins) {
	if !isTestifyFunc(pass, call, testifyOrderFuncs...) {
		return
	}
	e1, e2 := testifyCompareArgs(pass, call)
	if origins.isWallDur(e1) || origins.isWallDur(e2) {
		pass.Reportf(call.Pos(), "%s compares wall-clock duration in a Test function; move timing measurements to func Benchmark* or run under testing/synctest", calleeName(pass, call))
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
		return argAt(call, e1Idx), argAt(call, e2Idx)
	}
	// Fallback when parameter names are absent: skip leading TestingT or *Assertions.
	start := 0
	if params.Len() > 0 && isTestifyLeadingParam(params.At(0).Type()) {
		start = 1
	}
	return argAt(call, start), argAt(call, start+1)
}

func isTestifyLeadingParam(typ types.Type) bool {
	if ptr, ok := types.Unalias(typ).(*types.Pointer); ok {
		typ = ptr.Elem()
	}
	named, ok := types.Unalias(typ).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return false
	}
	pkg := named.Obj().Pkg().Path()
	return (pkg == "github.com/stretchr/testify/assert" || pkg == "github.com/stretchr/testify/require") &&
		(named.Obj().Name() == "TestingT" || named.Obj().Name() == "Assertions")
}

func checkMemProbe(pass *analysis.Pass, call *ast.CallExpr) {
	switch {
	case isPackageFunc(pass, call, "testing", "AllocsPerRun"),
		isPackageFunc(pass, call, "runtime", "ReadMemStats"),
		isPackageFunc(pass, call, "runtime/debug", "ReadGCStats", "SetMemoryLimit"):
		pass.Reportf(call.Pos(), "%s probes process-global allocations or memory in a Test function; move memory/allocation checks to func Benchmark* with b.ReportAllocs() and -benchmem", calleeName(pass, call))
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
	loopVar, op, boundExpr, ok := splitLoopCond(cond)
	if !ok {
		return nil, 0, false
	}
	loopObj := pass.TypesInfo.ObjectOf(loopVar)
	if loopObj == nil {
		return nil, 0, false
	}
	step, ok := linearLoopStep(pass, stmt.Post, loopObj, origins)
	if !ok || step == 0 {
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
		// iterations when we know loopObj's single constant initialization.
		v, ok := origins.initInts[loopObj]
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

// splitLoopCond normalizes `v < bound` or `bound > v` into (v, op, bound).
func splitLoopCond(cond *ast.BinaryExpr) (*ast.Ident, token.Token, ast.Expr, bool) {
	if id, ok := ast.Unparen(cond.X).(*ast.Ident); ok {
		return id, cond.Op, cond.Y, true
	}
	if id, ok := ast.Unparen(cond.Y).(*ast.Ident); ok {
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

// linearLoopStep returns the constant additive step of a for-loop post
// statement on loopObj (positive for increment, negative for decrement).
// Geometric loops (`i *= 2`, `i <<= 1`) return ok=false.
func linearLoopStep(pass *analysis.Pass, post ast.Stmt, loopObj types.Object, origins *funcOrigins) (int64, bool) {
	switch s := post.(type) {
	case *ast.IncDecStmt:
		id, ok := ast.Unparen(s.X).(*ast.Ident)
		if !ok || pass.TypesInfo.ObjectOf(id) != loopObj {
			return 0, false
		}
		if s.Tok == token.INC {
			return 1, true
		}
		if s.Tok == token.DEC {
			return -1, true
		}
	case *ast.AssignStmt:
		if len(s.Lhs) != 1 || len(s.Rhs) != 1 {
			return 0, false
		}
		id, ok := ast.Unparen(s.Lhs[0]).(*ast.Ident)
		if !ok || pass.TypesInfo.ObjectOf(id) != loopObj {
			return 0, false
		}
		switch s.Tok {
		case token.ADD_ASSIGN:
			v, ok := origins.resolveInt64(s.Rhs[0])
			return v, ok
		case token.SUB_ASSIGN:
			v, ok := origins.resolveInt64(s.Rhs[0])
			return -v, ok
		case token.ASSIGN:
			bin, ok := ast.Unparen(s.Rhs[0]).(*ast.BinaryExpr)
			if !ok {
				return 0, false
			}
			switch bin.Op {
			case token.ADD:
				if lhs, ok := ast.Unparen(bin.X).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(lhs) == loopObj {
					return origins.resolveInt64(bin.Y)
				}
				if rhs, ok := ast.Unparen(bin.Y).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(rhs) == loopObj {
					return origins.resolveInt64(bin.X)
				}
			case token.SUB:
				if lhs, ok := ast.Unparen(bin.X).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(lhs) == loopObj {
					v, ok := origins.resolveInt64(bin.Y)
					return -v, ok
				}
			default:
			}
		default:
		}
	}
	return 0, false
}

func loopInitExpr(init ast.Stmt, loopObj types.Object, pass *analysis.Pass) ast.Expr {
	assign, ok := init.(*ast.AssignStmt)
	if !ok || len(assign.Lhs) != len(assign.Rhs) {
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

func checkSQLGenerator(pass *analysis.Pass, fnBody *ast.BlockStmt, expr ast.Expr, parent ast.Node, reportedConsts map[*types.Const]bool) {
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
		pass.Reportf(expr.Pos(), "SQL %s generates %d rows in a Test function; use injectable small page/batch sizes in Test* or move to func Benchmark*", kind, bound)
	}
}

func largeSQLGeneratorBound(sql string) (string, int64, bool) {
	var maxGen int64
	for _, m := range generateSeriesRE.FindAllStringSubmatch(sql, -1) {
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

	locs := withRecursiveRE.FindAllStringIndex(sql, -1)
	if len(locs) == 0 {
		return "", 0, false
	}
	var maxRec int64
	for i, loc := range locs {
		end := len(sql)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		segment := sql[loc[1]:end]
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
// following `WITH RECURSIVE`, and returns the remainder of the current SQL
// statement (up to the first top-level semicolon).
func parseRecursiveCTEBodies(s string) (bodies []string, tail string) {
	pos := 0
	for pos < len(s) {
		pos = skipSQLSpacesAndComments(s, pos)
		// Find `AS` keyword followed by `(`.
		asIdx := findASOpenParen(s, pos)
		if asIdx < 0 {
			break
		}
		closeIdx := findMatchingParen(s, asIdx)
		if closeIdx < 0 {
			break
		}
		bodies = append(bodies, s[asIdx+1:closeIdx])
		pos = skipSQLSpacesAndComments(s, closeIdx+1)
		if pos < len(s) && s[pos] == ',' {
			pos++
			continue
		}
		break
	}
	stmtEnd := findTopLevelSemicolon(s, pos)
	return bodies, s[pos:stmtEnd]
}

// recursiveCTERows returns the generated row count for a single recursive CTE
// body when it is a numeric counter generator (`SELECT/VALUES <start> UNION
// [ALL] ...`). Hierarchy/graph CTEs without a numeric seed return 0.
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

	var maxRows int64
	hasWhereBound := false
	for _, m := range recursiveWhereRE.FindAllStringSubmatch(recPart, -1) {
		stop, err := parseSQLInt(m[2])
		if err != nil || stop < start {
			continue
		}
		hasWhereBound = true
		// `SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 4096` emits 1..4096
		// (stop - start + 1 rows); `<=` emits 1..4097 (stop - start + 2 rows).
		rows := stop - start + 1
		if m[1] == "<=" {
			rows++
		}
		if rows > maxRows {
			maxRows = rows
		}
	}
	for _, m := range recursiveLimitRE.FindAllStringSubmatch(recPart, -1) {
		if limit, err := parseSQLInt(m[1]); err == nil && limit > maxRows {
			maxRows = limit
		}
	}
	// If the numeric generator has no WHERE bound inside the CTE, check LIMIT
	// on the outer SELECT statement (e.g. `WITH RECURSIVE n(x) AS (SELECT 1
	// UNION ALL SELECT x+1 FROM n) SELECT x FROM n LIMIT 2000`).
	if !hasWhereBound {
		for _, m := range recursiveLimitRE.FindAllStringSubmatch(outerStmt, -1) {
			if limit, err := parseSQLInt(m[1]); err == nil && limit > maxRows {
				maxRows = limit
			}
		}
	}
	return maxRows
}

// findASOpenParen scans from start to find the `(` immediately following the
// CTE's `AS` keyword (skipping optional column list `(col1, col2)` and
// optional `MATERIALIZED` / `NOT MATERIALIZED`).
func findASOpenParen(s string, start int) int {
	depth := 0
	for i := start; i < len(s); {
		i = skipSQLSpacesAndComments(s, i)
		if i >= len(s) {
			return -1
		}
		ch := s[i]
		if ch == '\'' {
			i = skipSQLString(s, i)
			continue
		}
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
				k := skipSQLSpacesAndComments(s, i)
				// Skip optional `NOT MATERIALIZED` or `MATERIALIZED`.
				for {
					k = skipSQLSpacesAndComments(s, k)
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
				k = skipSQLSpacesAndComments(s, k)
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

func findMatchingParen(s string, openIdx int) int {
	depth := 0
	for i := openIdx; i < len(s); {
		switch s[i] {
		case '\'':
			i = skipSQLString(s, i)
		case '-':
			if i+1 < len(s) && s[i+1] == '-' {
				i = skipSQLLineComment(s, i)
				continue
			}
			i++
		case '/':
			if i+1 < len(s) && s[i+1] == '*' {
				i = skipSQLBlockComment(s, i)
				continue
			}
			i++
		case '(':
			depth++
			i++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
			i++
		default:
			i++
		}
	}
	return -1
}

func findTopLevelSemicolon(s string, start int) int {
	depth := 0
	for i := start; i < len(s); {
		switch s[i] {
		case '\'':
			i = skipSQLString(s, i)
		case '-':
			if i+1 < len(s) && s[i+1] == '-' {
				i = skipSQLLineComment(s, i)
				continue
			}
			i++
		case '/':
			if i+1 < len(s) && s[i+1] == '*' {
				i = skipSQLBlockComment(s, i)
				continue
			}
			i++
		case '(':
			depth++
			i++
		case ')':
			if depth > 0 {
				depth--
			}
			i++
		case ';':
			if depth == 0 {
				return i
			}
			i++
		default:
			i++
		}
	}
	return len(s)
}

func skipSQLSpacesAndComments(s string, i int) int {
	for i < len(s) {
		switch {
		case s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r':
			i++
		case s[i] == '-' && i+1 < len(s) && s[i+1] == '-':
			i = skipSQLLineComment(s, i)
		case s[i] == '/' && i+1 < len(s) && s[i+1] == '*':
			i = skipSQLBlockComment(s, i)
		default:
			return i
		}
	}
	return i
}

func skipSQLString(s string, i int) int {
	i++ // opening quote
	for i < len(s) {
		if s[i] == '\'' {
			if i+1 < len(s) && s[i+1] == '\'' {
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return len(s)
}

func skipSQLLineComment(s string, i int) int {
	if nl := strings.IndexByte(s[i:], '\n'); nl >= 0 {
		return i + nl + 1
	}
	return len(s)
}

func skipSQLBlockComment(s string, i int) int {
	if end := strings.Index(s[i+2:], "*/"); end >= 0 {
		return i + 2 + end + 2
	}
	return len(s)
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

func isTestFile(pass *analysis.Pass, n ast.Node) bool {
	return strings.HasSuffix(pass.Fset.Position(n.Pos()).Filename, "_test.go")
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
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	if fn != nil {
		return fn.Pkg() != nil && fn.Pkg().Path() == "testing" && slices.Contains(names, fn.Name())
	}
	// Handle testing.TB interface method calls.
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

func isPackageFunc(pass *analysis.Pass, call *ast.CallExpr, pkgPath string, names ...string) bool {
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != pkgPath {
		return false
	}
	return slices.Contains(names, fn.Name())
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

func isTestifyFunc(pass *analysis.Pass, call *ast.CallExpr, names ...string) bool {
	for _, path := range []string{"github.com/stretchr/testify/assert", "github.com/stretchr/testify/require"} {
		if isPackageFunc(pass, call, path, names...) {
			return true
		}
	}
	return false
}

func calleeName(pass *analysis.Pass, call *ast.CallExpr) string {
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	return fn.Pkg().Name() + "." + fn.Name()
}

func argAt(call *ast.CallExpr, i int) ast.Expr {
	if i < 0 || i >= len(call.Args) {
		return nil
	}
	return call.Args[i]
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
