package strict

import "time"

type fake struct{ now time.Time }

func (c *fake) Advance(d time.Duration) { c.now = c.now.Add(d) }
func (c *fake) After(d time.Duration)   {}

func prodWait() { <-time.After(time.Minute) }
