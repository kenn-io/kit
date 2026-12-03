package tickerfield

import clock "time"

// Once any code writes or takes the address of a Ticker's C field, an alias
// may have retargeted it, so ticker fields are no longer followed. Plain
// time.Tick channels are unaffected.
func fields(events chan clock.Time) {
	ticker := clock.NewTicker(clock.Second)
	defer ticker.Stop()
	ticker.C = events
	<-ticker.C

	shared := clock.NewTicker(clock.Second)
	defer shared.Stop()
	alias := shared
	alias.C = events
	<-shared.C

	other := clock.NewTicker(clock.Second)
	defer other.Stop()
	p := &other.C
	*p = events
	<-other.C

	<-clock.Tick(clock.Minute) // want "wait on time.Tick"
}
