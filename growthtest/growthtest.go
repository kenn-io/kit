// Package growthtest checks that an operation's deterministic cost grows no
// faster than a stated bound between a small and a large input size.
package growthtest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Measure returns the deterministic cost of run (for example, SQLite page
// reads or PostgreSQL EXPLAIN work units). It calls reset, when set, before
// each run and excludes reset from the cost so operations can consume their
// fixtures. Wall-clock timing and process-global allocation probes belong in
// func Benchmark* instead.
type Measure func(run, reset func()) float64

// Check describes the fixtures, measure, and acceptable growth.
type Check struct {
	// Small and Large are the sizes passed to Build. Small must be positive and
	// Large must exceed it.
	Small, Large int
	// Build prepares one size and returns its operation and a reset, which may
	// be nil. Run calls it once for Small, then once for Large.
	Build func(tb testing.TB, size int) (run, reset func())
	// Measure reports the deterministic cost of one size (such as query count,
	// page fetches, or EXPLAIN work units).
	Measure Measure
	// MaxRatio bounds large/small. Use the expected growth times a margin:
	// linear growth from 1k to 10k with a 2x margin uses 20; flat growth with
	// a 2x margin uses 2.
	MaxRatio float64
	// Floor is the smallest small cost Run trusts, in the measure's units, and
	// must be positive. Set it well below the small cost on the fastest
	// expected runner; if the small cost falls below Floor, increase Small.
	Floor float64
}

// Run builds and measures small, then large, and reports both costs and their
// ratio. It fails non-fatally when small is below Floor or growth exceeds
// MaxRatio. A small cost below Floor makes the ratio meaningless, so Run then
// reports only the Floor failure. Under -short it skips before validating or
// building fixtures.
func Run(tb testing.TB, c Check) {
	tb.Helper()
	if testing.Short() {
		tb.Skip("growthtest: growth checks skip under -short")
	}
	require.Positive(tb, c.Small, "Small must be positive")
	require.Greater(tb, c.Large, c.Small, "Large must exceed Small")
	require.Positive(tb, c.MaxRatio, "MaxRatio must be positive")
	require.Positive(tb, c.Floor, "Floor must be positive")
	require.NotNil(tb, c.Build, "Build must be set")
	require.NotNil(tb, c.Measure, "Measure must be set")
	run, reset := c.Build(tb, c.Small)
	small := c.Measure(run, reset)
	run, reset = c.Build(tb, c.Large)
	large := c.Measure(run, reset)
	ratio := large / small
	const report = "small(size=%d)=%g large(size=%d)=%g ratio=%g bound=%g"
	tb.Logf(report, c.Small, small, c.Large, large, ratio, c.MaxRatio)
	if assert.GreaterOrEqualf(tb, small, c.Floor, "small below Floor=%g; "+report, c.Floor, c.Small, small, c.Large, large, ratio, c.MaxRatio) {
		assert.LessOrEqualf(tb, large, small*c.MaxRatio, report, c.Small, small, c.Large, large, ratio, c.MaxRatio)
	}
}
