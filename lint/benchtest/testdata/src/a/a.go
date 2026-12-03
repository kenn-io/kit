package a

import (
	"runtime"
	"runtime/debug"
	"time"
)

// Non-test files are never reported by benchtest.
func prodProbe() {
	start := time.Now()
	if time.Since(start) > time.Second {
		return
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	var gc debug.GCStats
	debug.ReadGCStats(&gc)
	debug.SetMemoryLimit(1 << 20)
	for range 5000 {
		_ = 1
	}
	_ = `SELECT i FROM generate_series(1, 5000) i`
}
