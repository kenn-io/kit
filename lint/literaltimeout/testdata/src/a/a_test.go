package a

import (
	"context"
	"time"
)

func fixture(ctx context.Context) {
	_, _ = context.WithTimeout(ctx, 5*time.Second)
}
