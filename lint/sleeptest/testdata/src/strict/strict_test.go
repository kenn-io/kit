package strict

import (
	ctx "context"
	"net/http"
	"testing"
	st "testing/synctest"
	. "time"

	"github.com/stretchr/testify/assert"
	. "github.com/stretchr/testify/require"
)

type cfg struct {
	Timeout Duration
}

func waitHelper(timeout Duration) {}

var packageTimeout Duration

func budgets(t *testing.T, timeout Duration, deadline Time) {
	_, cancel := ctx.WithTimeout(t.Context(), timeout) // want "context.WithTimeout uses a wall-clock budget; wait on the event"
	cancel()
	_, cancel = ctx.WithDeadline(t.Context(), deadline) // want "context.WithDeadline uses a wall-clock budget"
	cancel()
	_, cancel = ctx.WithTimeoutCause(t.Context(), 29*Second, nil) // want "context.WithTimeoutCause uses a wall-clock budget"
	cancel()
	_, cancel = ctx.WithDeadlineCause(t.Context(), Now().Add(10*Second), nil) // want "context.WithDeadlineCause uses a wall-clock budget"
	cancel()
	<-After(10 * Second)                                                     // want "time.After uses a wall-clock budget"
	NewTimer(timeout).Stop()                                                 // want "time.NewTimer uses a wall-clock budget"
	AfterFunc(5*Second, func() {}).Stop()                                    // want "time.AfterFunc uses a wall-clock budget"
	Neverf(t, func() bool { return false }, Hour, Second, "idle")            // want "require.Neverf uses a wall-clock budget"
	New(t).Eventually(func() bool { return true }, 10*Second, Second)        // want "require.Eventually uses a wall-clock budget"
	EventuallyWithTf(t, func(*assert.CollectT) {}, timeout, Second, "ready") // want "require.EventuallyWithTf uses a wall-clock budget"

	// Long constant named fields, helper arguments, and standalone Now().Add.
	c := cfg{Timeout: 5 * Second}         // want "Timeout with budget 5s"
	c.Timeout = 10 * Second               // want "Timeout with budget 10s"
	_ = http.Client{Timeout: 29 * Second} // want "Timeout with budget 29s"
	waitHelper(3 * Second)                // want "waitHelper with budget 3s"
	_ = Now().Add(20 * Second)            // want "time.Now\\(\\).Add with budget 20s"
	packageTimeout = 5 * Second           // want "packageTimeout with budget 5s"

	// A limit of 30s or more only stops a hung test.
	_, cancel = ctx.WithTimeout(t.Context(), 30*Second)
	cancel()
	_, cancel = ctx.WithTimeoutCause(t.Context(), Hour, nil)
	cancel()
	_, cancel = ctx.WithDeadline(t.Context(), Now().Add(30*Second))
	cancel()
	select {
	case <-After(Minute):
	case <-t.Context().Done():
	}
	select {
	case <-(NewTimer(30 * Second).C):
	case <-t.Context().Done():
	}
	select {
	case now := <-After(30 * Second):
		_ = now
	case <-t.Context().Done():
	}
	NewTimer(30 * Second).Stop()
	AfterFunc(Hour, func() {}).Stop()
	New(t).Eventually(func() bool { return true }, 30*Second, Second)
	EventuallyWithTf(t, func(*assert.CollectT) {}, Minute, Second, "ready")
	_ = cfg{Timeout: 30 * Second}
	c.Timeout = Minute
	packageTimeout = 30 * Second
	waitHelper(30 * Second)
	_ = Now().Add(Hour)

	// A receive with nothing else to end it always waits out the timer.
	<-After(30 * Second)      // want "time.After uses a wall-clock budget"
	_ = <-(After(Minute))     // want "time.After uses a wall-clock budget"
	<-NewTimer(30 * Second).C // want "time.NewTimer uses a wall-clock budget"
	select {
	case <-After(Minute): // want "time.After uses a wall-clock budget"
	}
	select {
	case <-t.Context().Done():
		<-After(Minute) // want "time.After uses a wall-clock budget"
	default:
	}

	// Already-expired, zero, and negative budgets do not race the wall clock.
	_, cancel = ctx.WithDeadline(t.Context(), Time{})
	cancel()
	_, cancel = ctx.WithDeadline(t.Context(), Now())
	cancel()
	_, cancel = ctx.WithDeadlineCause(t.Context(), (Now()), nil)
	cancel()
	_, cancel = ctx.WithDeadline(t.Context(), Now().Add(-Second))
	cancel()
	_, cancel = ctx.WithTimeout(t.Context(), 0)
	cancel()
	_, cancel = ctx.WithTimeout(t.Context(), -Second)
	cancel()
	NewTimer(0).Stop()
	_ = cfg{Timeout: 0}
	_ = cfg{Timeout: -Second}
	c.Timeout = 0
	c.Timeout = -Second
	waitHelper(0)
	waitHelper(-Second)
	_ = Now().Add(-Minute)
	_ = Now().Add(0)
}

func named(t *testing.T) {
	func() {
		<-After(Second)
		_ = cfg{Timeout: 5 * Second}
		waitHelper(3 * Second)
		_ = Now().Add(Second)
	}()
}

func TestNamed(t *testing.T) {
	st.Test(t, named)
}

func TestFakeClock(t *testing.T) {
	c := new(fake)
	c.After(Hour)
	c.Advance(Hour)
}
