package gclplugin

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/golangci/plugin-module-register/register"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"

	"go.kenn.io/kit/lint/errtext"
	"go.kenn.io/kit/lint/sleeptest"
)

func analyzerNames(t *testing.T, p register.LinterPlugin) []string {
	t.Helper()
	analyzers, err := p.BuildAnalyzers()
	require.NoError(t, err)
	names := make([]string, 0, len(analyzers))
	for _, a := range analyzers {
		names = append(names, a.Name)
	}
	return names
}

func TestPluginIsRegistered(t *testing.T) {
	assert := assert.New(t)
	newPlugin, err := register.GetPlugin(Name)
	require.NoError(t, err)
	p, err := newPlugin(nil)
	require.NoError(t, err)
	assert.Equal([]string{"benchtest", "errtext", "interfacecheck", "nohttpmux", "sleeptest", "deadlinetest", "sqlcheck", "sqlclosecheck", "rowserrcheck", "testifyhelper"}, analyzerNames(t, p))
	assert.Equal(register.LoadModeTypesInfo, p.GetLoadMode())
	assert.False(errtext.IncludeTests)
	assert.True(sleeptest.HelperPackages)
	assert.False(sleeptest.Eventually)
	assert.False(sleeptest.Tickers)
	assert.False(sleeptest.AllBudgets)
}

func TestPluginSettings(t *testing.T) {
	assert := assert.New(t)
	t.Cleanup(func() {
		errtext.IncludeTests = false
		sleeptest.HelperPackages = true
		sleeptest.Eventually = false
		sleeptest.Tickers = false
		sleeptest.AllBudgets = false
	})
	p, err := New(map[string]any{
		"benchtest":    map[string]any{"enabled": true},
		"deadlinetest": map[string]any{"all-budgets": true},
		"disable":      []any{"sleeptest", "nohttpmux", "deadlinetest"},
		"errtext":      map[string]any{"include-tests": true},
		"sleeptest":    map[string]any{"helper-packages": false, "eventually": true, "tickers": true},
	})
	require.NoError(t, err)
	assert.Equal([]string{"benchtest", "errtext", "interfacecheck", "sqlcheck", "sqlclosecheck", "rowserrcheck", "testifyhelper"}, analyzerNames(t, p))
	assert.True(errtext.IncludeTests)
	assert.False(sleeptest.HelperPackages)
	assert.True(sleeptest.Eventually)
	assert.True(sleeptest.Tickers)
	assert.True(sleeptest.AllBudgets)

	// benchtest.enabled: false disables benchtest explicitly.
	p, err = New(map[string]any{
		"benchtest": map[string]any{"enabled": false},
	})
	require.NoError(t, err)
	assert.NotContains(analyzerNames(t, p), "benchtest")

	// disable overrides benchtest.enabled.
	p, err = New(map[string]any{
		"disable":   []any{"benchtest"},
		"benchtest": map[string]any{"enabled": true},
	})
	require.NoError(t, err)
	assert.NotContains(analyzerNames(t, p), "benchtest")
}

func TestPluginRejectsUnknownSettings(t *testing.T) {
	assert := assert.New(t)
	_, err := New(map[string]any{"disable": []any{"nope"}})
	require.ErrorContains(t, err, `unknown analyzer "nope"`)

	_, err = New(map[string]any{"bogus": true})
	assert.ErrorContains(err, "kennlint settings")
}

func TestTestifyHelperSettings(t *testing.T) {
	testdata, err := filepath.Abs(filepath.Join("..", "testifyhelper", "testdata"))
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		settings any
		fixtures []string
	}{
		{name: "default", fixtures: []string{"optional", "aliases"}},
		{name: "disabled", settings: map[string]any{"testifyhelper": map[string]any{"require-helpers": false}}, fixtures: []string{"optional", "aliases"}},
		{name: "enabled", settings: map[string]any{"testifyhelper": map[string]any{"require-helpers": true}}, fixtures: []string{"a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := New(tc.settings)
			require.NoError(t, err)
			analyzers, err := p.BuildAnalyzers()
			require.NoError(t, err)
			for _, a := range analyzers {
				if a.Name == "testifyhelper" {
					analysistest.Run(t, testdata, a, tc.fixtures...)
				}
			}
		})
	}
}

func TestDirectivePluginIsRegistered(t *testing.T) {
	newPlugin, err := register.GetPlugin("kennnolint")
	require.NoError(t, err)
	p, err := newPlugin(nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"kennnolint"}, analyzerNames(t, p))
}

func TestOptionalAnalyzers(t *testing.T) {
	names := []string{"cleanuporder", "errcollapse", "compatmarker", "detachedctx", "literaltimeout", "logdrop", "packagesize"}
	p, err := New(map[string]any{"enable": names, "compatmarker": map[string]any{"current-version": "v1.2.0"}})
	require.NoError(t, err)
	assert.Subset(t, analyzerNames(t, p), names)
	_, err = New(map[string]any{"enable": []string{"unknown"}})
	require.ErrorContains(t, err, "unknown optional analyzer")
}

func TestCompatmarkerRejectsInvalidVersion(t *testing.T) {
	p, err := New(map[string]any{"enable": []string{"compatmarker"}, "compatmarker": map[string]any{"current-version": "next"}})
	require.NoError(t, err)
	_, err = p.BuildAnalyzers()
	require.ErrorContains(t, err, "compatmarker current-version")
}

// The fixtures expect a.deliberate and package allowed to stay unreported,
// which holds only when the plugin hands the allow list to the analyzer.
func TestLiteralTimeoutAllowSetting(t *testing.T) {
	testdata, err := filepath.Abs(filepath.Join("..", "literaltimeout", "testdata"))
	require.NoError(t, err)
	p, err := New(map[string]any{
		"enable":         []string{"literaltimeout"},
		"literaltimeout": map[string]any{"allow": []string{"a.deliberate", "allowed"}},
	})
	require.NoError(t, err)
	analyzers, err := p.BuildAnalyzers()
	require.NoError(t, err)
	for _, a := range analyzers {
		if a.Name == "literaltimeout" {
			analysistest.Run(t, testdata, a, "a", "allowed")
			return
		}
	}
	require.Fail(t, "the plugin did not build literaltimeout")
}

func TestPackagesizeSettings(t *testing.T) {
	testdata, err := filepath.Abs(filepath.Join("..", "packagesize", "testdata"))
	require.NoError(t, err)
	build := func(ceilings ...string) ([]*analysis.Analyzer, error) {
		p, err := New(map[string]any{
			"enable":      []string{"packagesize"},
			"packagesize": map[string]any{"max-lines": 20, "ceilings": ceilings},
		})
		require.NoError(t, err)
		return p.BuildAnalyzers()
	}
	analyzers, err := build("allowed=25", "outgrown=24")
	require.NoError(t, err)
	i := slices.IndexFunc(analyzers, func(a *analysis.Analyzer) bool { return a.Name == "packagesize" })
	require.GreaterOrEqual(t, i, 0)
	analysistest.Run(t, testdata, analyzers[i], "large", "allowed", "outgrown")

	_, err = build("allowed")
	require.ErrorContains(t, err, "packagesize ceilings: want path=lines")
}
