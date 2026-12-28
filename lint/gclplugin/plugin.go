// Package gclplugin registers the kit analyzers as the "kennlint" module
// plugin for a custom golangci-lint build.
//
// Add it to .custom-gcl.yml:
//
//	version: v2.13.1
//	plugins:
//	  - module: go.kenn.io/kit
//	    import: go.kenn.io/kit/lint/gclplugin
//	    version: <kit version>
//
// and enable the linter in .golangci.yml under linters.settings.custom with
// type "module". Settings:
//
//	settings:
//	  disable: [deadlinetest]     # analyzer names to leave out
//	  benchtest:
//	    enabled: false            # disable benchtest (default true)
//	  errtext:
//	    include-tests: true       # also report err.Error() matching in tests
//	  sleeptest:
//	    helper-packages: false    # only check _test.go files (default true)
//	    eventually: true          # also report testify Eventually outside bubbles
//	    tickers: true             # also report waits on real tickers
//	  deadlinetest:
//	    all-budgets: true         # report wall-clock budgets under 30s or not constant
//	  testifyhelper:
//	    require-helpers: true     # require assert.New/require.New (default false)
//	  enable: [packagesize]       # optional analyzers to run
//	  packagesize:
//	    max-lines: 100000         # largest package, tests included (default 100000)
//	    ceilings:                 # larger packages, which may shrink but not grow
//	      - example.org/app/internal/store=160000
package gclplugin

import (
	"fmt"
	"slices"

	"github.com/golangci/plugin-module-register/register"
	"golang.org/x/tools/go/analysis"

	"go.kenn.io/kit/lint"
	"go.kenn.io/kit/lint/benchtest"
	"go.kenn.io/kit/lint/compatmarker"
	"go.kenn.io/kit/lint/errtext"
	"go.kenn.io/kit/lint/literaltimeout"
	"go.kenn.io/kit/lint/nolintdirective"
	"go.kenn.io/kit/lint/packagesize"
	"go.kenn.io/kit/lint/sleeptest"
	"go.kenn.io/kit/lint/testifyhelper"
)

// Name is the linter name used in golangci-lint configuration.
const Name = "kennlint"

// Settings is the plugin configuration accepted under linters.settings.custom.kennlint.settings.
type Settings struct {
	// Enable lists optional analyzers to run.
	Enable []string `json:"enable"`
	// Disable lists analyzer names that should not run.
	Disable []string `json:"disable"`
	// Benchtest configures the benchtest analyzer.
	Benchtest BenchtestSettings `json:"benchtest"`
	// Literaltimeout configures the optional timeout policy check.
	Literaltimeout struct {
		Allow []string `json:"allow"`
	} `json:"literaltimeout"`
	// Packagesize configures the optional limit on the size of a package.
	Packagesize struct {
		MaxLines int      `json:"max-lines"`
		Ceilings []string `json:"ceilings"` // path=lines; golangci-lint changes the case of map keys
	} `json:"packagesize"`
	// Compatmarker compares shim markers against the current released version.
	Compatmarker struct {
		CurrentVersion string `json:"current-version"`
	} `json:"compatmarker"`
	// Errtext configures the errtext analyzer.
	Errtext ErrtextSettings `json:"errtext"`
	// Sleeptest configures the sleeptest analyzer.
	Sleeptest SleeptestSettings `json:"sleeptest"`
	// Deadlinetest configures the deadlinetest analyzer.
	Deadlinetest DeadlinetestSettings `json:"deadlinetest"`
	// Testifyhelper configures the testifyhelper analyzer.
	Testifyhelper TestifyhelperSettings `json:"testifyhelper"`
}

// BenchtestSettings configures the benchtest analyzer.
type BenchtestSettings struct {
	// Enabled runs benchtest inside the kennlint golangci-lint plugin.
	// nil means the analyzer default (true).
	Enabled *bool `json:"enabled"`
}

// TestifyhelperSettings configures the testifyhelper analyzer.
type TestifyhelperSettings struct {
	// RequireHelpers requires local assert and require helpers for repeated calls.
	// Canonical naming checks remain enabled when false (the default).
	RequireHelpers bool `json:"require-helpers"`
}

// ErrtextSettings configures the errtext analyzer.
type ErrtextSettings struct {
	IncludeTests bool `json:"include-tests"`
}

// SleeptestSettings configures the sleeptest analyzer.
type SleeptestSettings struct {
	// HelperPackages also checks packages named testutil or ending in
	// "test". nil means the analyzer default (true).
	HelperPackages *bool `json:"helper-packages"`
	// Eventually also reports testify Eventually, EventuallyWithT, and Never
	// outside a bubble.
	Eventually bool `json:"eventually"`
	// Tickers also reports blocking receives and ranges on time.Tick and
	// time.NewTicker outside a bubble.
	Tickers bool `json:"tickers"`
}

// DeadlinetestSettings configures the deadlinetest analyzer.
type DeadlinetestSettings struct {
	// AllBudgets reports positive wall-clock budgets under 30s, or not constant,
	// including variable budgets and test helper packages.
	AllBudgets bool `json:"all-budgets"`
}

func init() {
	register.Plugin(Name, New)
	register.Plugin("kennnolint", func(any) (register.LinterPlugin, error) { return &directivePlugin{}, nil })
}

// New builds the plugin from decoded settings.
func New(conf any) (register.LinterPlugin, error) {
	settings, err := register.DecodeSettings[Settings](conf)
	if err != nil {
		return nil, fmt.Errorf("kennlint settings: %w", err)
	}
	optional := lint.OptionalAnalyzers()
	for _, name := range settings.Enable {
		if !slices.ContainsFunc(optional, func(a *analysis.Analyzer) bool { return a.Name == name }) {
			return nil, fmt.Errorf("kennlint settings: unknown optional analyzer %q", name)
		}
	}
	known := append(lint.Analyzers(), optional...)
	for _, name := range settings.Disable {
		if !slices.ContainsFunc(known, func(a *analysis.Analyzer) bool { return a.Name == name }) {
			return nil, fmt.Errorf("kennlint settings: unknown analyzer %q in disable", name)
		}
	}
	return &plugin{settings: settings}, nil
}

type plugin struct {
	settings Settings
}

func (p *plugin) BuildAnalyzers() ([]*analysis.Analyzer, error) {
	errtext.IncludeTests = p.settings.Errtext.IncludeTests
	sleeptest.HelperPackages = p.settings.Sleeptest.HelperPackages == nil || *p.settings.Sleeptest.HelperPackages
	sleeptest.Eventually = p.settings.Sleeptest.Eventually
	sleeptest.Tickers = p.settings.Sleeptest.Tickers
	sleeptest.AllBudgets = p.settings.Deadlinetest.AllBudgets
	var analyzers []*analysis.Analyzer
	enabled := lint.Analyzers()
	for _, a := range lint.OptionalAnalyzers() {
		if slices.Contains(p.settings.Enable, a.Name) {
			enabled = append(enabled, a)
		}
	}
	for _, a := range enabled {
		if slices.Contains(p.settings.Disable, a.Name) {
			continue
		}
		if a.Name == benchtest.Analyzer.Name && p.settings.Benchtest.Enabled != nil && !*p.settings.Benchtest.Enabled {
			continue
		}
		switch a.Name {
		case compatmarker.Analyzer.Name:
			a = compatmarker.New()
			if err := a.Flags.Set("current-version", p.settings.Compatmarker.CurrentVersion); err != nil {
				return nil, fmt.Errorf("compatmarker current-version: %w", err)
			}
		case literaltimeout.Analyzer.Name:
			a = literaltimeout.New(p.settings.Literaltimeout.Allow)
		case packagesize.Analyzer.Name:
			limits := packagesize.Limits{MaxLines: p.settings.Packagesize.MaxLines}
			for _, c := range p.settings.Packagesize.Ceilings {
				if err := limits.AddCeiling(c); err != nil {
					return nil, fmt.Errorf("packagesize ceilings: %w", err)
				}
			}
			a = packagesize.New(limits)
		case testifyhelper.Analyzer.Name:
			a = testifyhelper.New(p.settings.Testifyhelper.RequireHelpers)
		}

		analyzers = append(analyzers, a)
	}
	return analyzers, nil
}

func (p *plugin) GetLoadMode() string {
	return register.LoadModeTypesInfo
}

type directivePlugin struct{}

func (*directivePlugin) BuildAnalyzers() ([]*analysis.Analyzer, error) {
	var names []string
	for _, a := range append(lint.Analyzers(), lint.OptionalAnalyzers()...) {
		names = append(names, a.Name)
	}
	return []*analysis.Analyzer{nolintdirective.New(names)}, nil
}

func (*directivePlugin) GetLoadMode() string { return register.LoadModeTypesInfo }
