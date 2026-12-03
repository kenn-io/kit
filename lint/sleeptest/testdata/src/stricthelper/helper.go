package testutil

import "time"

func Wait() { <-time.After(time.Minute) } // want "time.After uses a wall-clock budget"
