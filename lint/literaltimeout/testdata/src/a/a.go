package a

import (
	c "context"
	"net/http"
	"time"
)

type client = http.Client
type other struct{ Timeout time.Duration }

// policy is the maximum wait for a response.
const policy = 2 * time.Second

func check[T any](ctx c.Context, budget time.Duration, deadline time.Time, _ T) {
	_, _ = c.WithTimeout(ctx, 2*time.Second) // want "take the timeout from configuration"
	timeout := c.WithTimeoutCause
	_, _ = timeout(ctx, time.Second, nil)                     // want "take the timeout from configuration"
	_, _ = c.WithDeadline(ctx, time.Now().Add(3*time.Second)) // want "take the timeout from configuration"
	after := time.Now().Add
	_, _ = c.WithDeadlineCause(ctx, after(time.Minute), nil) // want "take the timeout from configuration"
	_ = client{Timeout: 100}                                 // want "take the timeout from configuration"
	_, _ = c.WithDeadline(ctx, deadline)
	_, _ = c.WithTimeout(ctx, budget)
	_, _ = c.WithTimeout(ctx, policy)
	_ = other{Timeout: time.Second}
	_ = client{Timeout: policy}
}

func deliberate(ctx c.Context) {
	_, _ = c.WithTimeout(ctx, time.Second)
}
