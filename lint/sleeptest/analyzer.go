// Package sleeptest reports time.Sleep calls in test files that run outside a
// testing/synctest bubble. Real sleeps make tests slow and timing-dependent;
// inside synctest.Test the sleep advances a fake clock instead.
//
// A bubble is the body of a function passed to synctest.Test (or the older
// synctest.Run): a literal written inline, or a declared function or
// function-valued variable passed by name. Sleeps anywhere inside that body,
// including nested closures and goroutines, are fine. A helper that sleeps
// and is merely called from inside a bubble cannot be recognized statically
// and is reported; give such helpers a channel to wait on or a sleep
// function to call instead.
//
// Test files are *_test.go files. With the helper-packages flag (on by
// default) files in packages named testutil or ending in "test", such as
// pkgtest, are checked too. The eventually flag (off by default) also
// reports testify's Eventually, EventuallyWithT, and Never, and their f
// variants, outside bubbles, for repositories that decide polling assertions
// should be replaced by signals.
//
// The optional tickers check reports waits on time.Tick and time.NewTicker.
// DeadlineAnalyzer's all-budgets mode also checks test helper packages and
// reports wall-clock budgets under 30s or not constant.
//
// By default DeadlineAnalyzer (deadlinetest) reports sub-second wall-clock budgets in
// _test.go files outside a bubble: context.WithTimeout, WithTimeoutCause,
// WithDeadline, and WithDeadlineCause, time.After, NewTimer, and AfterFunc,
// and the waitFor argument of testify's Eventually and EventuallyWithT and
// their f variants. It also checks duration fields in literals and assignments,
// duration arguments to statically resolved same-module functions and methods,
// and standalone time.Now().Add deadlines. Duration fields and helper
// parameters must have timeout, deadline, budget, or wait as a camelCase
// word in their names; intervals, ticks, and delays are cadences, not
// budgets. Standalone Add checks apply regardless of the
// destination name. Duration elements in maps and slices, closures, and
// interface calls are out of scope. Same-module helper calls from _test.go files are checked;
// helper package source files themselves are not scanned. A short budget
// fails on a loaded CI runner even when the code is correct. Only constant
// budgets are reported. Zero and negative budgets are reported only for
// polling assertions, and Never and Neverf budgets only when zero or
// negative: a short Never checks fewer times under
// load but cannot fail, while one with no budget passes vacuously.
package sleeptest

import (
	"go/ast"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/inspect"
	"golang.org/x/tools/go/ast/inspector"

	"go.kenn.io/kit/lint/internal/astutil"
	"go.kenn.io/kit/lint/internal/bubble"
)

// Analyzer reports time.Sleep calls in _test.go files outside synctest bubbles.
var Analyzer = &analysis.Analyzer{
	Name:     "sleeptest",
	Doc:      "reports time.Sleep in test files outside a testing/synctest bubble",
	Requires: []*analysis.Analyzer{inspect.Analyzer, bubble.Analyzer},
	Run:      run,
}

const diagnosticMessage = "time.Sleep in a test outside a synctest bubble; wait on a channel or signal, or run the test under testing/synctest"

// HelperPackages extends the check from _test.go files to every file in a
// package named testutil or with a name ending in "test".
var HelperPackages = true

// Eventually also reports testify's Eventually, EventuallyWithT, and Never
// outside a bubble. They poll on a wall clock just like a sleep does.
var Eventually bool

// Tickers reports receives and ranges that wait on a real ticker.
var Tickers bool

func init() {
	Analyzer.Flags.BoolVar(&Tickers, "tickers", false, "also report waits on time.Tick and time.NewTicker outside a bubble")
	Analyzer.Flags.BoolVar(&HelperPackages, "helper-packages", true, "also check packages named testutil or ending in \"test\"")
	Analyzer.Flags.BoolVar(&Eventually, "eventually", false, "also report testify Eventually, EventuallyWithT, and Never outside a bubble")
}

const eventuallyMessage = "%s in a test outside a synctest bubble polls the wall clock; wait on a channel or signal, or run the test under testing/synctest"

func run(pass *analysis.Pass) (any, error) {
	helperPackage := HelperPackages && isHelperPackage(pass.Pkg.Name())
	if !helperPackage && !hasTestFiles(pass) {
		return nil, nil
	}
	inspect := pass.ResultOf[inspect.Analyzer].(*inspector.Inspector)
	inBubble := bubble.Of(pass).Contains
	if Tickers {
		checkTickerWaits(pass, inspect, func(n ast.Node) bool {
			return (helperPackage || astutil.IsTestFile(pass, n)) && !inBubble(n)
		})
	}
	preorderChecked(pass, inspect, helperPackage, []ast.Node{(*ast.CallExpr)(nil)}, func(n ast.Node) {
		call := n.(*ast.CallExpr)
		switch {
		case astutil.IsPackageFunc(pass, call, "time", "Sleep"):
			if !inBubble(call) {
				pass.Reportf(call.Pos(), "%s", diagnosticMessage)
			}
		case Eventually && astutil.IsTestifyFunc(pass, call, astutil.TestifyPollingFuncs...):
			if !inBubble(call) {
				pass.Reportf(call.Pos(), eventuallyMessage, astutil.CalleeName(pass, call))
			}
		}
	})

	return nil, nil
}

// preorderChecked visits every file of a helper package, and only the test
// files of another package.
func preorderChecked(pass *analysis.Pass, inspect *inspector.Inspector, helperPackage bool, nodeTypes []ast.Node, visit func(ast.Node)) {
	if helperPackage {
		inspect.Preorder(nodeTypes, visit)
	} else {
		astutil.PreorderFiles(pass, inspect, true, nodeTypes, func(c inspector.Cursor) { visit(c.Node()) })
	}
}

func isHelperPackage(name string) bool {
	name = strings.TrimSuffix(name, "_test")
	return name == "testutil" || strings.HasSuffix(name, "test")
}

func hasTestFiles(pass *analysis.Pass) bool {
	for _, f := range pass.Files {
		if astutil.IsTestFile(pass, f) {
			return true
		}
	}
	return false
}
