package testutil

import "time"

func Wait() { <-time.After(time.Second) } // want "time.After uses a wall-clock budget"
