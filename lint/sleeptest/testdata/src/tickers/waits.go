package testutil

import (
	"testing"
	"testing/synctest"
	clock "time"
)

type fakeTicker struct {
	C <-chan clock.Time
}

type tickerPtr *clock.Ticker

var pkgTicks = clock.Tick(clock.Minute)

func subscribe() (<-chan clock.Time, error) { return nil, nil }

func waits(events chan clock.Time, enabled bool, byKey map[string]<-chan clock.Time) {
	ticks := clock.Tick(clock.Minute)
	<-ticks // want "wait on time.Tick"
	alias := ticks
	<-alias    // want "wait on time.Tick"
	<-pkgTicks // want "wait on time.Tick"

	ticker := clock.NewTicker(clock.Second)
	defer ticker.Stop()
	c := ticker.C
	select {
	case <-c: // want "wait on time.NewTicker"
	case <-events:
	}
	select {
	case v := <-c: // want "wait on time.NewTicker"
		_ = v
	case <-events:
	}
	for range clock.Tick(clock.Hour) { // want "wait on time.Tick"
		break
	}
	<-clock.NewTicker(clock.Second).C // want "wait on time.NewTicker"
	var tp tickerPtr = clock.NewTicker(clock.Second)
	<-tp.C // want "wait on time.NewTicker"
	select {
	case events <- <-ticks: // want "wait on time.Tick"
	default:
	}

	// Non-blocking selects and ticker construction without waits stay unreported.
	clock.NewTicker(clock.Second).Stop()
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

	// Reassigned, address-taken, and fake channels must not produce false positives.
	reassigned := clock.Tick(clock.Minute)
	reassigned = events
	<-reassigned

	multi := clock.Tick(clock.Minute)
	multi, _ = subscribe()
	<-multi

	commaOK := clock.Tick(clock.Minute)
	commaOK, _ = byKey["k"]
	<-commaOK

	var closureChan <-chan clock.Time = events
	fn := func() { closureChan = clock.Tick(clock.Second) }
	_ = fn
	<-closureChan

	branched := (<-chan clock.Time)(events)
	if enabled {
		branched = clock.Tick(clock.Minute)
		branched = events
	}
	<-branched

	nested := clock.Tick(clock.Second)
	{
		nested = events
	}
	<-nested

	addrTaken := clock.Tick(clock.Second)
	p := &addrTaken
	*p = events
	<-addrTaken

	swapped := clock.Tick(clock.Second)
	swapped, saved := events, swapped
	<-swapped
	_ = saved

	ft := fakeTicker{C: events}
	<-ft.C
}

func TestVirtual(t *testing.T) {
	synctest.Test(t, named)
	synctest.Test(t, func(t *testing.T) {
		ticks := clock.Tick(clock.Second)
		<-ticks
	})
}

func named(t *testing.T) {
	func() { <-clock.NewTicker(clock.Second).C }()
}
