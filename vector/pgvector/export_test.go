package pgvector

import (
	"context"
	"database/sql"

	"go.kenn.io/kit/vector"
)

// LookupMetricOnForTest looks gen up through q and returns its metric.
func (s *Store[K, G]) LookupMetricOnForTest(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, gen G, lock bool,
) (vector.Metric, error) {
	row, err := s.lookup(ctx, q, gen, lock)
	return row.metric, err
}
