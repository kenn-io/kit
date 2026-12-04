package tickerderef

import clock "time"

// After writing C through an explicit dereference, the ticker may wait on an event channel, so its receives are
// not reported. Plain time.Tick channels are unaffected.
func fields(events chan clock.Time) {
	ticker := clock.NewTicker(clock.Second)
	defer ticker.Stop()
	(*ticker).C = events
	<-ticker.C

	<-clock.Tick(clock.Minute) // want "wait on time.Tick"
}
