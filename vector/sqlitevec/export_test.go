package sqlitevec

import (
	"context"
	"sync"
	"testing"

	"go.kenn.io/kit/search/sqlquery"
	"go.kenn.io/kit/vector"
)

func (s *Store[K, G]) PendingQueryForTest(columns string, cursor bool) string {
	return s.pendingQuery(columns, cursor)
}

func (s *Store[K, G]) CoverageQueryForTest(where string) string {
	return s.coverageQuery(where)
}

// QueryGenerationSQLForTest builds the exact statement QueryGeneration
// executes plus its bind arguments, so external tests can EXPLAIN its query
// plan against a real database.
func (s *Store[K, G]) QueryGenerationSQLForTest(
	ordinal int64, query []float32, limit int,
) (string, []any, error) {
	layout := generationLayout{ordinal: ordinal, dimension: len(query), metric: vector.MetricCosine}
	return s.queryGenerationSQL(layout, false), append(layout.distanceArgs(query), limit, ordinal), nil
}

// LookupGenerationMetricOnForTest looks gen up through q and returns the metric
// searches would rank it by.
func (s *Store[K, G]) LookupGenerationMetricOnForTest(ctx context.Context, q sqlquery.Queryer, gen G) (vector.Metric, error) {
	layout, err := s.lookupGenerationOn(ctx, q, gen)
	return layout.metric, err
}

// Scan paths for ForceScanPathForTest.
const (
	ScanAuto = iota
	ScanForce
	ScanVec0
)

// ForceScanPathForTest makes every read in the process take one path until
// the test ends. Tests that use it must not run in parallel.
func ForceScanPathForTest(tb testing.TB, mode int32) {
	tb.Helper()
	scanMode.Store(mode)
	tb.Cleanup(func() { scanMode.Store(ScanAuto) })
}

// AfterScanForTest runs fn between a read's scan and its validating statement
// until the test ends.
func AfterScanForTest(tb testing.TB, fn func()) {
	tb.Helper()
	scanAfter.Store(&fn)
	tb.Cleanup(func() { scanAfter.Store(nil) })
}

// ScanHelpersFreeForTest reports how many helper tokens the budget has free.
func ScanHelpersFreeForTest() int {
	free := 0
	for scanHelpers.TryAcquire(1) {
		free++
	}
	scanHelpers.Release(int64(free))
	return free
}

// HoldScanHelpersForTest drains the helper budget and returns a function that
// restores it. The test cleanup also restores the budget if the test fails.
func HoldScanHelpersForTest(tb testing.TB) func() {
	tb.Helper()
	var held int64
	for scanHelpers.TryAcquire(1) {
		held++
	}
	var once sync.Once
	release := func() { once.Do(func() { scanHelpers.Release(held) }) }
	tb.Cleanup(release)
	return release
}
