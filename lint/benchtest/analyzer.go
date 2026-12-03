// Package benchtest reports benchmarks, memory probes, env-gated scale drills,
// and large-N seeding loops smuggled into Test functions.
//
// Performance and allocation measurements belong in func Benchmark* (run with
// -bench and -benchmem), where the Go testing harness controls iteration counts,
// warmup, and reporting. Putting them in func Test* slows down `go test ./...`
// and flakes on loaded CI runners.
//
// Only func Test*(t *testing.T) functions in *_test.go files are checked,
// excluding nodes inside testing/synctest bubbles. Benchmark*, Fuzz*, Example*,
// TestMain, and standalone helper functions are not reported.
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

const largeLoopBound int64 = 1000

var (
	generateSeriesRE = regexp.MustCompile(`(?i)\bgenerate_series\s*\(\s*([0-9_]+)\s*,\s*([0-9_]+)(?:\s*,\s*([0-9_]+))?\s*\)`)
	withRecursiveRE  = regexp.MustCompile(`(?i)\bwith\s+recursive\b`)
	recursiveSeedRE  = regexp.MustCompile(`(?i)(?:values\s*\(\s*|select\s+)(\d+)\s*(?:\)|\bunion\b)`)
	recursiveWhereRE = regexp.MustCompile(`(?i)\bwhere\b[^;)]*?(<=|<)\s*(\d+)`)
	recursiveLimitRE = regexp.MustCompile(`(?i)\blimit\s+(\d+)`)
)

func run(pass *analysis.Pass) (any, error) {
	insp := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	inBubble := bubble.Checker(pass, insp)

	insp.Preorder([]ast.Node{(*ast.FuncDecl)(nil)}, func(n ast.Node) {
		fn := n.(*ast.FuncDecl)
		if !isTestFile(pass, fn) || !isTestFunc(pass, fn) || fn.Body == nil || inBubble(fn.Body) {
			return
		}
		checkTestFunc(pass, fn, inBubble)
	})
	return nil, nil
}

func checkTestFunc(pass *analysis.Pass, fn *ast.FuncDecl, inBubble func(ast.Node) bool) {
	origins := collectWallOrigins(pass, fn.Body, inBubble)

	// Track signals for Rule 3 (env-gated scale/perf drills disguised as Test*).
	var hasEnv, hasSkip, hasSince bool

	// Track parent nodes while walking so we can detect polling loops and avoid
	// duplicate checks on sub-expressions of constant string concatenations.
	var stack []ast.Node
	ast.Inspect(fn.Body, func(n ast.Node) bool {
		if n == nil {
			stack = stack[:len(stack)-1]
			return false
		}
		if inBubble(n) {
			return false
		}
		parent := parentNode(stack)
		stack = append(stack, n)

		switch node := n.(type) {
		case *ast.CallExpr:
			if isPackageFunc(pass, node, "os", "Getenv", "LookupEnv") {
				hasEnv = true
			}
			if isTestingSkip(pass, node) {
				hasSkip = true
			}
			if isPackageFunc(pass, node, "time", "Since") {
				hasSince = true
			}
			checkMemProbe(pass, node)
			checkTestifyDurationCompare(pass, node, origins)

		case *ast.BinaryExpr:
			if isOrderOp(node.Op) && (origins.isWallDur(node.X) || origins.isWallDur(node.Y)) {
				if !isPollingLoopCompare(pass, stack) {
					pass.Reportf(node.Pos(), "wall-clock duration comparison in Test function makes the test timing-dependent; move timing measurements to func Benchmark* or run under testing/synctest")
				}
			}

		case *ast.RangeStmt:
			if bound, ok := constantInt64(pass, node.X); ok && bound >= largeLoopBound {
				if !isByteOrSizeLoop(pass, node.X, bound) {
					pass.Reportf(node.Pos(), "large constant loop bound %d in Test function suggests seeding or benchmarking; use injectable small page/batch sizes in Test* or move to func Benchmark*", bound)
				}
			}

		case *ast.ForStmt:
			if boundExpr, iters, ok := constantForLoopIterations(pass, node); ok && iters >= largeLoopBound {
				if !isByteOrSizeLoop(pass, boundExpr, iters) {
					pass.Reportf(node.Pos(), "large constant loop bound %d in Test function suggests seeding or benchmarking; use injectable small page/batch sizes in Test* or move to func Benchmark*", iters)
				}
			}
		}

		// Rule 4b: SQL string literals / maximal constant string expressions.
		if expr, ok := n.(ast.Expr); ok {
			checkSQLGenerator(pass, expr, parent)
		}

		return true
	})

	// Rule 3: env-gated or timed scale/perf/stress/soak/drill Test* functions.
	if isScaleDrillName(fn.Name.Name) {
		switch {
		case hasEnv && hasSkip:
			pass.Reportf(fn.Name.Pos(), "%s looks like an env-gated scale or performance drill in a Test function; move it to func Benchmark*", fn.Name.Name)
		case hasSince:
			pass.Reportf(fn.Name.Pos(), "%s measures wall-clock duration in a scale or performance Test function; move it to func Benchmark*", fn.Name.Name)
		}
	}
}

// wallOrigins tracks local variables derived from time.Now() or wall-clock
// durations (time.Since or time.Time.Sub involving a wall-clock time).
type wallOrigins struct {
	pass     *analysis.Pass
	wallTime map[types.Object]bool
	wallDur  map[types.Object]bool
}

func collectWallOrigins(pass *analysis.Pass, body *ast.BlockStmt, inBubble func(ast.Node) bool) *wallOrigins {
	o := &wallOrigins{
		pass:     pass,
		wallTime: map[types.Object]bool{},
		wallDur:  map[types.Object]bool{},
	}

	type binding struct {
		obj types.Object
		rhs ast.Expr
	}
	var bindings []binding

	ast.Inspect(body, func(n ast.Node) bool {
		if n == nil || inBubble(n) {
			return false
		}
		switch stmt := n.(type) {
		case *ast.AssignStmt:
			if len(stmt.Lhs) != len(stmt.Rhs) {
				return true
			}
			for i, lhs := range stmt.Lhs {
				id, ok := ast.Unparen(lhs).(*ast.Ident)
				if !ok || id.Name == "_" {
					continue
				}
				if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
					bindings = append(bindings, binding{obj: obj, rhs: stmt.Rhs[i]})
				}
			}
		case *ast.ValueSpec:
			if len(stmt.Names) != len(stmt.Values) {
				return true
			}
			for i, id := range stmt.Names {
				if id.Name == "_" {
					continue
				}
				if obj := pass.TypesInfo.Defs[id]; obj != nil {
					bindings = append(bindings, binding{obj: obj, rhs: stmt.Values[i]})
				}
			}
		}
		return true
	})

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
		}
		if !changed {
			break
		}
	}
	return o
}

func (o *wallOrigins) isWallTime(expr ast.Expr) bool {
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

func (o *wallOrigins) isWallDur(expr ast.Expr) bool {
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
		if isTimeMethod(o.pass, e, "Sub") {
			recv := methodReceiver(o.pass, e)
			if recv == nil && len(e.Args) == 2 {
				return o.isWallTime(e.Args[0]) || o.isWallTime(e.Args[1])
			}
			return o.isWallTime(recv) || o.isWallTime(argAt(e, 0))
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
		if _, ok := o.pass.TypesInfo.Types[e.Fun]; ok && o.pass.TypesInfo.Types[e.Fun].IsType() && len(e.Args) == 1 {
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
// timeout`), inside an `if` that breaks/returns from an enclosing ForStmt (not
// a RangeStmt table loop), or inside a testify Eventually/Never polling callback.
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
			if !bodyExitsLoop(p.Body) {
				return false
			}
			return hasEnclosingPollLoop(stack[:idx])
		default:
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

func bodyExitsLoop(body *ast.BlockStmt) bool {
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
		}
	}
	return false
}

// hasEnclosingPollLoop reports whether stack contains an enclosing *ast.ForStmt
// (crossing no FuncLit or RangeStmt boundary), i.e. a plain loop rather than a
// table-driven range loop or subtest closure.
func hasEnclosingPollLoop(ancestors []ast.Node) bool {
	for _, ancestor := range slices.Backward(ancestors) {
		switch ancestor.(type) {
		case *ast.ForStmt:
			return true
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

func checkTestifyDurationCompare(pass *analysis.Pass, call *ast.CallExpr, origins *wallOrigins) {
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
func constantForLoopIterations(pass *analysis.Pass, stmt *ast.ForStmt) (ast.Expr, int64, bool) {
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
	step, ok := linearLoopStep(pass, stmt.Post, loopObj)
	if !ok || step == 0 {
		return nil, 0, false
	}

	initVal, hasInit, initConst := loopInitValue(pass, stmt.Init, loopObj)
	if hasInit && !initConst {
		return nil, 0, false
	}

	boundVal, ok := constantInt64(pass, boundExpr)
	if !ok {
		return nil, 0, false
	}

	switch {
	case step > 0 && (op == token.LSS || op == token.LEQ):
		start := int64(0)
		if hasInit {
			start = initVal
		}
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
		if !hasInit {
			return nil, 0, false
		}
		negStep := -step
		if op == token.GTR {
			if initVal <= boundVal {
				return nil, 0, false
			}
			// For downward loops, the large bound lives in Init.
			return loopInitExpr(stmt.Init, loopObj, pass), (initVal - boundVal + negStep - 1) / negStep, true
		}
		if initVal < boundVal {
			return nil, 0, false
		}
		return loopInitExpr(stmt.Init, loopObj, pass), (initVal-boundVal)/negStep + 1, true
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
func linearLoopStep(pass *analysis.Pass, post ast.Stmt, loopObj types.Object) (int64, bool) {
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
			v, ok := constantInt64(pass, s.Rhs[0])
			return v, ok
		case token.SUB_ASSIGN:
			v, ok := constantInt64(pass, s.Rhs[0])
			return -v, ok
		case token.ASSIGN:
			bin, ok := ast.Unparen(s.Rhs[0]).(*ast.BinaryExpr)
			if !ok {
				return 0, false
			}
			switch bin.Op {
			case token.ADD:
				if lhs, ok := ast.Unparen(bin.X).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(lhs) == loopObj {
					return constantInt64(pass, bin.Y)
				}
				if rhs, ok := ast.Unparen(bin.Y).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(rhs) == loopObj {
					return constantInt64(pass, bin.X)
				}
			case token.SUB:
				if lhs, ok := ast.Unparen(bin.X).(*ast.Ident); ok && pass.TypesInfo.ObjectOf(lhs) == loopObj {
					v, ok := constantInt64(pass, bin.Y)
					return -v, ok
				}
			default:
			}
		default:
		}
	}
	return 0, false
}

func loopInitValue(pass *analysis.Pass, init ast.Stmt, loopObj types.Object) (val int64, hasInit, isConst bool) {
	expr := loopInitExpr(init, loopObj, pass)
	if expr == nil {
		return 0, false, false
	}
	v, ok := constantInt64(pass, expr)
	return v, true, ok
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

// isByteOrSizeLoop reports whether a loop bound expression represents a byte or
// buffer size rather than a large row/iteration count. Power-of-two bounds
// (1024, 4096, 65536, ...) are treated as byte/size constants unless the bound
// expression names a row/record/item count.
func isByteOrSizeLoop(pass *analysis.Pass, boundExpr ast.Expr, bound int64) bool {
	if boundExpr == nil {
		return false
	}
	if hasRowCountName(boundExpr) {
		return false
	}
	if hasByteSizeShape(pass, boundExpr) {
		return true
	}
	return isPowerOfTwo(bound)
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

func hasByteSizeShape(pass *analysis.Pass, expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		if found {
			return false
		}
		switch node := n.(type) {
		case *ast.BinaryExpr:
			if node.Op == token.SHL {
				found = true
				return false
			}
			if node.Op == token.MUL {
				if v, ok := constantInt64(pass, node.X); ok && v == 1024 {
					found = true
					return false
				}
				if v, ok := constantInt64(pass, node.Y); ok && v == 1024 {
					found = true
					return false
				}
			}
		case *ast.Ident:
			for _, w := range splitWords(node.Name) {
				switch w {
				case "byte", "bytes", "size", "sizes", "buf", "buffer",
					"chunk", "chunks", "block", "blocks",
					"kb", "mb", "gb", "kib", "mib", "gib",
					"len", "length", "cap", "capacity",
					"char", "chars", "rune", "runes", "bit", "bits",
					"width", "height", "pixel", "pixels":
					found = true
					return false
				}
			}
		}
		return true
	})
	return found
}

func checkSQLGenerator(pass *analysis.Pass, expr ast.Expr, parent ast.Node) {
	// Check only maximal constant string expressions so `"a" + "b"` is examined
	// once as a single string and not again on each child literal.
	if pExpr, ok := parent.(ast.Expr); ok {
		if tv, ok := pass.TypesInfo.Types[pExpr]; ok && tv.Value != nil && tv.Value.Kind() == constant.String {
			return
		}
	}
	tv, ok := pass.TypesInfo.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return
	}
	sql := constant.StringVal(tv.Value)
	if kind, bound, ok := largeSQLGeneratorBound(sql); ok {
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
		segment := sql[loc[0]:end]
		start := int64(1)
		hasStart := false
		if m := recursiveSeedRE.FindStringSubmatch(segment); len(m) == 2 {
			if v, err := parseSQLInt(m[1]); err == nil {
				start = v
				hasStart = true
			}
		}
		for _, m := range recursiveWhereRE.FindAllStringSubmatch(segment, -1) {
			stop, err := parseSQLInt(m[2])
			if err != nil {
				continue
			}
			var rows int64
			if hasStart && stop >= start {
				rows = stop - start
				if m[1] == "<=" {
					rows++
				}
			} else if !hasStart {
				rows = stop
			}
			if rows > maxRec {
				maxRec = rows
			}
		}
		for _, m := range recursiveLimitRE.FindAllStringSubmatch(segment, -1) {
			limit, err := parseSQLInt(m[1])
			if err != nil {
				continue
			}
			if limit > maxRec {
				maxRec = limit
			}
		}
	}
	if maxRec >= largeLoopBound {
		return "WITH RECURSIVE", maxRec, true
	}
	return "", 0, false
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
	fn := typeutil.StaticCallee(pass.TypesInfo, call)
	if fn != nil {
		return fn.Pkg() != nil && fn.Pkg().Path() == "testing" && slices.Contains([]string{"Skip", "Skipf", "SkipNow"}, fn.Name())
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
	return ok && m.Pkg() != nil && m.Pkg().Path() == "testing" && slices.Contains([]string{"Skip", "Skipf", "SkipNow"}, m.Name())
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

func parentNode(stack []ast.Node) ast.Node {
	if len(stack) == 0 {
		return nil
	}
	return stack[len(stack)-1]
}
