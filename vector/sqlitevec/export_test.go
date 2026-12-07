package sqlitevec

import (
	"context"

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
	return s.queryGenerationSQL(layout), append(layout.distanceArgs(query), limit, ordinal), nil
}

func (s *Store[K, G]) QueryGenerationWindowSQLForTest(ordinal int64, query []float32, limit int) (string, []any) {
	layout := generationLayout{ordinal: ordinal, dimension: len(query), metric: vector.MetricCosine}
	return s.queryGenerationWindowSQL(layout), append(layout.distanceArgs(query), limit+1, ordinal, limit)
}

// LookupGenerationMetricOnForTest looks gen up through q and returns the metric
// searches would rank it by.
func (s *Store[K, G]) LookupGenerationMetricOnForTest(ctx context.Context, q sqlquery.Queryer, gen G) (vector.Metric, error) {
	layout, err := s.lookupGenerationOn(ctx, q, gen)
	return layout.metric, err
}
