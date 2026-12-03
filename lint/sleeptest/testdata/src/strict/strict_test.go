package strict

import (
	ctx "context"
	"testing"
	st "testing/synctest"
	. "time"

	"github.com/stretchr/testify/assert"
	. "github.com/stretchr/testify/require"
)

func budgets(t *testing.T, timeout Duration, deadline Time) {
	_, cancel := ctx.WithTimeout(t.Context(), timeout) // want "context.WithTimeout uses a wall-clock budget; wait on the event"
	cancel()
	_, cancel = ctx.WithDeadline(t.Context(), deadline) // want "context.WithDeadline uses a wall-clock budget"
	cancel()
	_, cancel = ctx.WithTimeoutCause(t.Context(), Hour, nil) // want "context.WithTimeoutCause uses a wall-clock budget"
	cancel()
	_, cancel = ctx.WithDeadlineCause(t.Context(), Now().Add(Hour), nil) // want "context.WithDeadlineCause uses a wall-clock budget"
	cancel()
	<-After(Minute)                                                       // want "time.After uses a wall-clock budget"
	NewTimer(timeout).Stop()                                              // want "time.NewTimer uses a wall-clock budget"
	AfterFunc(Hour, func() {}).Stop()                                     // want "time.AfterFunc uses a wall-clock budget"
	Neverf(t, func() bool { return false }, Hour, Second, "idle")         // want "require.Neverf uses a wall-clock budget"
	New(t).Eventually(func() bool { return true }, Minute, Second)        // want "require.Eventually uses a wall-clock budget"
	EventuallyWithTf(t, func(*assert.CollectT) {}, Hour, Second, "ready") // want "require.EventuallyWithTf uses a wall-clock budget"
}

func named(t *testing.T) {
	func() { <-After(Hour) }()
}

func TestNamed(t *testing.T) {
	st.Test(t, named)
}

func TestFakeClock(t *testing.T) {
	c := new(fake)
	c.After(Hour)
	c.Advance(Hour)
}
