package a

import (
	c "context"
	"net/http"
	"time"
)

type client = http.Client
type other struct{ Timeout time.Duration }
type wrapped struct{ http.Client }
type seconds int
type budget time.Duration

// policy is the maximum wait for a response.
const policy = 2 * time.Second

// pause is the wait between two attempts.
const pause = 500 * time.Millisecond

// attempts is how many times a request is tried.
const attempts = 3

// limit is the response budget in whole seconds.
const limit seconds = 5

// requestBudget is the budget for one request.
const requestBudget = budget(5 * time.Second)

// waitSeconds is the wait for a slow peer, in seconds.
const waitSeconds = 2.5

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

// Expressions over named constants already name the policy.
func composed(ctx c.Context) {
	_, _ = c.WithTimeout(ctx, policy-pause)
	_, _ = c.WithTimeout(ctx, attempts*policy)
	_, _ = c.WithTimeout(ctx, time.Duration(requestBudget))
	_, _ = c.WithTimeout(ctx, (policy))
	_, _ = c.WithTimeout(ctx, time.Duration(limit)*time.Second)
	_, _ = c.WithTimeout(ctx, time.Second*attempts)
	_, _ = c.WithTimeout(ctx, time.Duration(int64(limit)*int64(time.Second)))
	_, _ = c.WithTimeout(ctx, time.Duration(float64(time.Second)*waitSeconds))
	_, _ = c.WithTimeout(ctx, time.Duration(2.5*float64(time.Second))) // want "take the timeout from configuration"
	_, _ = c.WithTimeout(ctx, time.Duration(int64(time.Second)))       // want "take the timeout from configuration"
	_, _ = c.WithTimeout(ctx, 2*policy)                                // want "take the timeout from configuration"
	_, _ = c.WithTimeout(ctx, policy+time.Second)                      // want "take the timeout from configuration"
	_, _ = c.WithTimeout(ctx, time.Duration(5))                        // want "take the timeout from configuration"
	_, _ = c.WithTimeout(ctx, -time.Second)                            // want "take the timeout from configuration"
	_, _ = c.WithTimeout(ctx, time.Second*time.Second)                 // want "take the timeout from configuration"
}

// Zero disables the client timeout; it is not a budget.
func unlimited() {
	_ = client{Timeout: 0}
	var stream client
	stream.Timeout = 0
}

func assigned(configured time.Duration) {
	var direct client
	direct.Timeout = 5 * time.Second // want "take the timeout from configuration"
	var embedded wrapped
	embedded.Timeout = time.Minute // want "take the timeout from configuration"
	pointer := &client{}
	pointer.Timeout, direct.Timeout = policy, 30*time.Second // want "take the timeout from configuration"
	direct.Timeout = configured
	var unrelated other
	unrelated.Timeout = time.Second
	var server http.Server
	server.ReadTimeout = time.Second
}

func deliberate(ctx c.Context) {
	_, _ = c.WithTimeout(ctx, time.Second)
	var direct client
	direct.Timeout = time.Second
}

func _(ctx c.Context) {
	_, _ = c.WithTimeout(ctx, time.Second) // want "take the timeout from configuration"
}
