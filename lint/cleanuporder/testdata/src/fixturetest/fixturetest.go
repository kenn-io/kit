// Package fixturetest is a helper package whose functions register cleanups.
package fixturetest

import "testing"

// Worker writes into a directory in the background until stopped.
type Worker struct{ Dir string }

// Stop waits for background writes to finish.
func (w *Worker) Stop() {}

// NewWorker registers the worker's stop as a cleanup.
func NewWorker(t testing.TB) *Worker { // want NewWorker:"registersCleanup"
	w := &Worker{}
	t.Cleanup(w.Stop)
	return w
}

// Indirect registers through NewWorker.
func Indirect(t testing.TB) *Worker { return NewWorker(t) } // want Indirect:"registersCleanup"

// Scratch only creates a directory; it registers no stop.
func Scratch(t testing.TB) string { return t.TempDir() }

// Restarted starts a new worker in dir after the old one stops.
func Restarted(t testing.TB, dir string) *Worker { // want Restarted:"registersCleanup"
	w := NewWorker(t)
	late := t.TempDir() // want `t.TempDir is called after the cleanup registered at line 27 for w, so Go removes the directory while w still uses it; call t.TempDir before line 27`
	w.Dir = late
	return w
}
