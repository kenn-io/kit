// Package lint owns the shared Go lint policy for kenn-io repositories: the
// custom go/analysis analyzers, the canonical golangci-lint configuration, and
// the module plugin that lets a custom golangci-lint build run them.
//
// Consumers normally do not import this package directly. They build a custom
// golangci-lint binary that includes go.kenn.io/kit/lint/gclplugin and render
// their .golangci.yml with the kennlint command in go.kenn.io/kit/cmd/kennlint.
package lint

import (
	"golang.org/x/tools/go/analysis"

	"go.kenn.io/kit/lint/benchtest"
	"go.kenn.io/kit/lint/cleanuporder"
	"go.kenn.io/kit/lint/compatmarker"
	"go.kenn.io/kit/lint/detachedctx"
	"go.kenn.io/kit/lint/errcollapse"
	"go.kenn.io/kit/lint/errtext"
	"go.kenn.io/kit/lint/interfacecheck"
	"go.kenn.io/kit/lint/literaltimeout"
	"go.kenn.io/kit/lint/logdrop"
	"go.kenn.io/kit/lint/nohttpmux"
	"go.kenn.io/kit/lint/packagesize"
	"go.kenn.io/kit/lint/sleeptest"
	"go.kenn.io/kit/lint/sqlcheck"
	"go.kenn.io/kit/lint/sqlownership"
	"go.kenn.io/kit/lint/testifyhelper"
)

// Analyzers returns the default kit analyzers in a stable order.
func Analyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{
		benchtest.Analyzer,
		errtext.Analyzer,
		interfacecheck.Analyzer,
		nohttpmux.Analyzer,
		sleeptest.Analyzer,
		sleeptest.DeadlineAnalyzer,
		sqlcheck.Analyzer,
		sqlownership.CloseAnalyzer,
		sqlownership.ErrAnalyzer,
		testifyhelper.Analyzer,
	}
}

// OptionalAnalyzers returns the checks that require explicit adoption.
func OptionalAnalyzers() []*analysis.Analyzer {
	return []*analysis.Analyzer{
		cleanuporder.Analyzer,
		compatmarker.Analyzer,
		detachedctx.Analyzer,
		errcollapse.Analyzer,
		literaltimeout.Analyzer,
		logdrop.Analyzer,
		packagesize.Analyzer,
	}
}
