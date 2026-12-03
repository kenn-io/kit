package pgvector

import (
	"context"

	"go.kenn.io/kit/vector"
)

// LockedGenerationMetricForTest looks gen up the way SaveVectors does, in a
// transaction with the row locked, and returns the metric it would save by.
func (s *Store[K, G]) LockedGenerationMetricForTest(ctx context.Context, gen G) (vector.Metric, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	row, err := s.lookup(ctx, tx, gen, true)
	return row.metric, err
}
