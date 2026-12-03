package tickeraddr

import clock "time"

// After taking the address of a Ticker's C field, the ticker may wait on an event channel, so its receives are
// not reported. Plain time.Tick channels are unaffected.
func fields(events chan clock.Time) {
	ticker := clock.NewTicker(clock.Second)
	defer ticker.Stop()
	p := &ticker.C
	*p = events
	<-ticker.C

	<-clock.Tick(clock.Minute) // want "wait on time.Tick"
}
