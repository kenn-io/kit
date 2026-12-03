package tickerpromoted

import clock "time"

type wrapped struct{ *clock.Ticker }

// After writing C through an embedding struct, the ticker may wait on an event channel, so its receives are
// not reported. Plain time.Tick channels are unaffected.
func fields(events chan clock.Time) {
	ticker := clock.NewTicker(clock.Second)
	defer ticker.Stop()
	w := wrapped{ticker}
	w.C = events
	<-ticker.C

	<-clock.Tick(clock.Minute) // want "wait on time.Tick"
}
