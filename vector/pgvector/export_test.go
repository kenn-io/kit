package pgvector

import (
	"context"
	"database/sql"

	"go.kenn.io/kit/vector"
)

// LookupMetricOnForTest looks gen up through q the way SaveVectors does, with
// the row locked, and returns the metric it would save by.
func (s *Store[K, G]) LookupMetricOnForTest(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, gen G,
) (vector.Metric, error) {
	row, err := s.lookup(ctx, q, gen, true)
	return row.metric, err
}
