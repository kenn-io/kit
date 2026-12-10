package sleeptest

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"
	"time"
	"unicode"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"
	"golang.org/x/tools/go/types/typeutil"

	"go.kenn.io/kit/lint/internal/astutil"
	"go.kenn.io/kit/lint/internal/bubble"
)

// DeadlineAnalyzer reports sub-second wall-clock budgets in _test.go files
// outside synctest bubbles.
var DeadlineAnalyzer = &analysis.Analyzer{
	Name:     "deadlinetest",
	Doc:      "reports sub-second named time budgets, deadlines, timers, and testify polling budgets in test files outside a testing/synctest bubble",
	Requires: []*analysis.Analyzer{inspect.Analyzer},
	Run:      runDeadline,
}

// AllBudgets reports wall-clock APIs even when their duration or deadline
// comes from a variable. It also checks test helper packages in strict mode.
// Constant limits of hangGuard or more are allowed.
var AllBudgets bool

// hangGuard is the shortest limit that only stops a hung test, so strict mode
// leaves it alone.
const hangGuard = 30 * time.Second

func init() {
	DeadlineAnalyzer.Flags.BoolVar(&AllBudgets, "all-budgets", false, "report wall-clock budgets under 30s, or not constant, in tests and test helper packages")
}

const deadlineMessage = "%s with budget %s in a test outside a synctest bubble races the wall clock; wait on a real event, or run the test under testing/synctest"

func runDeadline(pass *analysis.Pass) (any, error) {
	helperPackage := AllBudgets && isHelperPackage(pass.Pkg.Name())
	if !helperPackage && !hasTestFiles(pass) {
		return nil, nil
	}
	inspect := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	inBubble := bubble.Checker(pass, inspect)
	waited := waitedTimers(pass, inspect)
	report := func(node ast.Node, arg ast.Expr, name string, kind budgetKind) {
		if budget, ok := constantDuration(pass, arg); ok && (kind.reports(budget) || (AllBudgets && budget > 0 && budget < hangGuard)) {
			pass.Reportf(node.Pos(), deadlineMessage, name, budget)
		}
	}
	// WithDeadline owns its inline Add diagnostic.
	deadlines := map[ast.Node]bool{}
	inspect.Preorder([]ast.Node{(*ast.CallExpr)(nil)}, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		if astutil.IsPackageFunc(pass, call, "context", "WithDeadline", "WithDeadlineCause") && nowPlus(pass, astutil.ArgAt(call, 1)) != nil {
			deadlines[ast.Unparen(astutil.ArgAt(call, 1))] = true
		}
	})
	inspect.Preorder([]ast.Node{(*ast.CallExpr)(nil), (*ast.CompositeLit)(nil), (*ast.AssignStmt)(nil)}, func(n ast.Node) {
		if (!helperPackage && !astutil.IsTestFile(pass, n)) || inBubble(n) {
			return
		}
		switch n := n.(type) {
		case *ast.CallExpr:
			if arg, kind := budgetArg(pass, n); arg != nil {
				if AllBudgets {
					if kind == timerBudget && immediateTimer(pass, n, arg) {
						return
					}
					// Never waits out its whole window, so a long one is not a guard.
					if kind != absenceBudget && !waited[n] && isHangGuard(pass, arg) {
						return
					}
					pass.Reportf(n.Pos(), "%s uses a wall-clock budget; wait on the event (a channel, a returned error, or a process exit), or run inside synctest.Test", astutil.CalleeName(pass, n))
				} else {
					report(n, arg, astutil.CalleeName(pass, n), kind)
				}
				return
			}
			if arg := nowPlus(pass, n); arg != nil {
				if !deadlines[n] {
					report(n, arg, "time.Now().Add", timerBudget)
				}
				return
			}
			fn := typeutil.StaticCallee(pass.TypesInfo, n)
			if fn == nil || fn.Pkg() == nil {
				return
			}
			path := fn.Pkg().Path()
			if path != pass.Pkg.Path() && (pass.Module == nil || (path != pass.Module.Path && !strings.HasPrefix(path, pass.Module.Path+"/"))) {
				return
			}
			sig, ok := pass.TypesInfo.TypeOf(n.Fun).(*types.Signature)
			if !ok {
				return
			}
			for i, arg := range n.Args {
				param := i
				if sig.Variadic() && param >= sig.Params().Len()-1 {
					if n.Ellipsis.IsValid() {
						break
					}
					param = sig.Params().Len() - 1
					if budgetName(sig.Params().At(param).Name()) && isDuration(sig.Params().At(param).Type().(*types.Slice).Elem()) {
						report(arg, arg, fn.Name(), timerBudget)
					}
				} else if param < sig.Params().Len() && budgetName(sig.Params().At(param).Name()) && isDuration(sig.Params().At(param).Type()) {
					report(arg, arg, fn.Name(), timerBudget)
				}
			}
		case *ast.CompositeLit:
			typ := pass.TypesInfo.TypeOf(n)
			if typ == nil {
				return
			}
			if ptr, ok := typ.Underlying().(*types.Pointer); ok {
				typ = ptr.Elem()
			}
			fields, ok := typ.Underlying().(*types.Struct)
			if !ok {
				return
			}
			for i, elt := range n.Elts {
				value := elt
				var field *types.Var
				if kv, ok := elt.(*ast.KeyValueExpr); ok {
					key, ok := kv.Key.(*ast.Ident)
					if !ok {
						continue
					}
					field, _ = pass.TypesInfo.Uses[key].(*types.Var)
					value = kv.Value
				} else if i < fields.NumFields() {
					field = fields.Field(i)
				}
				if field != nil && budgetName(field.Name()) && isDuration(field.Type()) {
					report(value, value, field.Name(), timerBudget)
				}
			}
		case *ast.AssignStmt:
			if n.Tok != token.ASSIGN || len(n.Lhs) != len(n.Rhs) {
				return
			}
			for i, lhs := range n.Lhs {
				var id *ast.Ident
				switch lhs := ast.Unparen(lhs).(type) {
				case *ast.Ident:
					id = lhs
				case *ast.SelectorExpr:
					id = lhs.Sel
				default:
					continue
				}
				v, ok := pass.TypesInfo.Uses[id].(*types.Var)
				if ok && (v.IsField() || astutil.IsPackageVar(v)) && budgetName(v.Name()) && isDuration(v.Type()) {
					report(n.Rhs[i], n.Rhs[i], v.Name(), timerBudget)
				}
			}
		}
	})
	return nil, nil
}

// budgetKind says which constant budgets of a wall-clock call are reported.
type budgetKind int

const (
	// timerBudget reports positive sub-second budgets; a zero or negative
	// timer fires at once, so its outcome does not depend on timing.
	timerBudget budgetKind = iota
	// pollingBudget reports every sub-second budget; a zero one still passes
	// or fails by timing.
	pollingBudget
	// absenceBudget reports zero and negative budgets, which pass vacuously.
	// A short positive one checks fewer times under load but cannot fail.
	absenceBudget
)

func (k budgetKind) reports(budget time.Duration) bool {
	switch k {
	case timerBudget:
		return budget > 0 && budget < time.Second
	case pollingBudget:
		return budget < time.Second
	case absenceBudget:
		return budget <= 0
	}
	return false
}

// budgetArg returns the duration argument of a call that waits on the wall
// clock, or nil when the call is not one of those, and which of its budgets
// are reported.
func budgetArg(pass *analysis.Pass, call *ast.CallExpr) (ast.Expr, budgetKind) {
	switch {
	case astutil.IsPackageFunc(pass, call, "context", "WithTimeout", "WithTimeoutCause"):
		return astutil.ArgAt(call, 1), timerBudget
	case astutil.IsPackageFunc(pass, call, "context", "WithDeadline", "WithDeadlineCause"):
		if AllBudgets {
			return astutil.ArgAt(call, 1), timerBudget
		}
		return nowPlus(pass, astutil.ArgAt(call, 1)), timerBudget
	case astutil.IsPackageFunc(pass, call, "time", "After", "NewTimer", "AfterFunc"):
		return astutil.ArgAt(call, 0), timerBudget
	case astutil.IsTestifyFunc(pass, call, "Never", "Neverf"):
		return astutil.ArgAt(call, waitForIndex(pass, call)), absenceBudget
	case astutil.IsTestifyFunc(pass, call, astutil.TestifyPollingFuncs...):
		return astutil.ArgAt(call, waitForIndex(pass, call)), pollingBudget
	}
	return nil, timerBudget
}

// waitedTimers returns the time.After and time.NewTimer calls whose channel is
// received with no other select case to end the wait, so the test sits out the
// whole duration however long it is.
func waitedTimers(pass *analysis.Pass, inspect *inspector.Inspector) map[ast.Node]bool {
	waited := map[ast.Node]bool{}
	guarded := map[ast.Node]bool{}
	// Preorder visits a select before the receives in its cases.
	inspect.Preorder([]ast.Node{(*ast.SelectStmt)(nil), (*ast.UnaryExpr)(nil)}, func(n ast.Node) {
		switch n := n.(type) {
		case *ast.SelectStmt:
			if len(n.Body.List) < 2 {
				return
			}
			for _, clause := range n.Body.List {
				var recv ast.Expr
				switch comm := clause.(*ast.CommClause).Comm.(type) {
				case *ast.ExprStmt:
					recv = comm.X
				case *ast.AssignStmt:
					recv = comm.Rhs[0]
				default:
					continue
				}
				guarded[ast.Unparen(recv)] = true
			}
		case *ast.UnaryExpr:
			if n.Op != token.ARROW || guarded[n] {
				return
			}
			ch := ast.Unparen(n.X)
			if sel, ok := ch.(*ast.SelectorExpr); ok && sel.Sel.Name == "C" {
				ch = ast.Unparen(sel.X)
			}
			if call, ok := ch.(*ast.CallExpr); ok && astutil.IsPackageFunc(pass, call, "time", "After", "NewTimer") {
				waited[call] = true
			}
		}
	})
	return waited
}

// nowPlus returns d when expr is written directly as time.Now().Add(d).
func nowPlus(pass *analysis.Pass, expr ast.Expr) ast.Expr {
	add, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok {
		return nil
	}
	if !astutil.IsPackageFunc(pass, add, "time", "Add") {
		return nil
	}
	sel, ok := ast.Unparen(add.Fun).(*ast.SelectorExpr)
	if !ok {
		return nil
	}
	now, ok := ast.Unparen(sel.X).(*ast.CallExpr)
	if !ok || !astutil.IsPackageFunc(pass, now, "time", "Now") {
		return nil
	}
	return astutil.ArgAt(add, 0)
}

// waitForIndex finds the waitFor parameter by name in the call's own
// signature, so package functions, *Assertions methods, and method
// expressions, which differ by a leading t or receiver, resolve alike.
func waitForIndex(pass *analysis.Pass, call *ast.CallExpr) int {
	sig, ok := pass.TypesInfo.TypeOf(call.Fun).(*types.Signature)
	if !ok {
		return -1
	}
	params := sig.Params()
	for i := range params.Len() {
		if params.At(i).Name() == "waitFor" {
			return i
		}
	}
	return -1
}

// budgetName limits handoffs to names with a camelCase or snake_case word,
// singular or plural, that names a time budget. Polling intervals, ticks,
// and retry delays are cadences: a short one speeds a test up and cannot
// fail it.
func budgetName(name string) bool {
	runes := []rune(name)
	start := 0
	for i := 1; i <= len(runes); i++ {
		if i < len(runes) && !wordBoundary(runes, i) {
			continue
		}
		word := strings.ToLower(strings.Trim(string(runes[start:i]), "_"))
		switch strings.TrimSuffix(word, "s") {
		case "timeout", "deadline", "budget", "wait":
			return true
		}
		start = i
	}
	return false
}

// wordBoundary reports whether a new word starts at runes[i]: after an
// underscore, at a lower-to-upper change, or at the last capital of an
// acronym followed by a lowercase letter, as in HTTPTimeout.
func wordBoundary(runes []rune, i int) bool {
	prev, cur := runes[i-1], runes[i]
	switch {
	case prev == '_' || cur == '_':
		return true
	case unicode.IsUpper(cur) && !unicode.IsUpper(prev):
		return true
	case unicode.IsUpper(cur) && i+1 < len(runes) && unicode.IsLower(runes[i+1]):
		return true
	}
	return false
}

func isDuration(typ types.Type) bool {
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "time" && named.Obj().Name() == "Duration"
}

// immediateTimer reports whether a timer or deadline call expires immediately
// (zero or negative constant duration, a deadline of time.Now(), or the zero
// time.Time{} literal), so it cannot race the wall clock.
func immediateTimer(pass *analysis.Pass, call *ast.CallExpr, arg ast.Expr) bool {
	if astutil.IsPackageFunc(pass, call, "context", "WithDeadline", "WithDeadlineCause") {
		if isZeroTimeLit(pass, arg) {
			return true
		}
		if now, ok := ast.Unparen(arg).(*ast.CallExpr); ok && astutil.IsPackageFunc(pass, now, "time", "Now") {
			return true
		}
		arg = nowPlus(pass, arg)
	}
	budget, ok := constantDuration(pass, arg)
	return ok && budget <= 0
}

// isHangGuard reports whether a duration, or a deadline written as
// time.Now().Add(d), is a constant of at least hangGuard.
func isHangGuard(pass *analysis.Pass, arg ast.Expr) bool {
	if d := nowPlus(pass, arg); d != nil {
		arg = d
	}
	budget, ok := constantDuration(pass, arg)
	return ok && budget >= hangGuard
}

func isZeroTimeLit(pass *analysis.Pass, expr ast.Expr) bool {
	lit, ok := ast.Unparen(expr).(*ast.CompositeLit)
	if !ok || len(lit.Elts) != 0 {
		return false
	}
	typ := pass.TypesInfo.TypeOf(lit)
	if typ == nil {
		return false
	}
	named, ok := types.Unalias(typ).(*types.Named)
	return ok && named.Obj().Pkg() != nil && named.Obj().Pkg().Path() == "time" && named.Obj().Name() == "Time"
}

func constantDuration(pass *analysis.Pass, expr ast.Expr) (time.Duration, bool) {
	if expr == nil {
		return 0, false
	}
	value := pass.TypesInfo.Types[expr].Value
	if value == nil {
		return 0, false
	}
	n, exact := constant.Int64Val(constant.ToInt(value))
	return time.Duration(n), exact
}
