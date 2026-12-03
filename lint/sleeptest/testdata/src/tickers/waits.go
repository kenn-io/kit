package testutil

import (
	"testing"
	"testing/synctest"
	clock "time"
)

func waits(events chan clock.Time) {
	ticks := clock.Tick(clock.Minute)
	<-ticks // want "wait on time.Tick"
	ticker := clock.NewTicker(clock.Second)
	defer ticker.Stop()
	c := ticker.C
	select {
	case <-c: // want "wait on time.NewTicker"
	case <-events:
	}
	for range clock.Tick(clock.Hour) { // want "wait on time.Tick"
		break
	}
	<-clock.NewTicker(clock.Second).C // want "wait on time.NewTicker"
	select {
	case <-ticks:
	default:
	}
	select {
	case _, ok := <-c:
		_ = ok
	default:
	}
	<-events
	ticks = events
	<-ticks
}

func TestVirtual(t *testing.T) {
	synctest.Test(t, named)
}
func named(t *testing.T) {
	func() { <-clock.NewTicker(clock.Second).C }()
}
