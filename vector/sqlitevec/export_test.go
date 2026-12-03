package sqlitevec

import (
	"context"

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

// GenerationMetricForTest looks gen up the way searches do and returns the
// metric they would rank it by.
func (s *Store[K, G]) GenerationMetricForTest(ctx context.Context, gen G) (vector.Metric, error) {
	layout, err := s.lookupGeneration(ctx, gen)
	return layout.metric, err
}
