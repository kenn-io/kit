package a

import (
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

// Non-test files are never reported by benchtest, even when a function has a
// valid Test*(t *testing.T) name and signature.
func TestProdFileIgnored(t *testing.T) {
	start := time.Now()
	if time.Since(start) > time.Second {
		t.Fail()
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
