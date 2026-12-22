package a

import (
	"image"
	"image/color"
	"os"
	"runtime"
	rdebug "runtime/debug"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/growthtest"
)

func doWork()        {}
func execSQL(string) {}
func ready() bool    { return false }

const pkgSeedSQL = `INSERT INTO docs SELECT i FROM generate_series(1, 5000) i`

// --- Rule 1: Wall-clock duration comparisons ---

func TestWallClockDurationComparisons(t *testing.T) {
	start := time.Now()
	doWork()
	if time.Since(start) > 100*time.Millisecond { // want "wall-clock duration comparison in Test function"
		t.Fail()
	}
	elapsed := time.Since(start)
	if elapsed < time.Second { // want "wall-clock duration comparison in Test function"
		t.Fail()
	}
	if elapsed.Milliseconds() >= 50 { // want "wall-clock duration comparison in Test function"
		t.Fail()
	}
	perItem := elapsed / 10
	if perItem <= 5*time.Millisecond { // want "wall-clock duration comparison in Test function"
		t.Fail()
	}

	end := time.Now()
	diff := end.Sub(start)
	if diff > 200*time.Millisecond { // want "wall-clock duration comparison in Test function"
		t.Fail()
	}
	if time.Time.Sub(end, start) > time.Second { // want "wall-clock duration comparison in Test function"
		t.Fail()
	}
	utcStart := time.Now().UTC()
	if end.Sub(utcStart) > time.Second { // want "wall-clock duration comparison in Test function"
		t.Fail()
	}
	assert.Less(t, time.Now().Sub(time.Now().Add(-time.Hour)), time.Second) // want "assert.Less compares wall-clock duration"

	assert.Less(t, time.Since(start), time.Second)           // want "assert.Less compares wall-clock duration"
	assert.Lessf(t, elapsed, time.Second, "too slow")        // want "assert.Lessf compares wall-clock duration"
	assert.LessOrEqual(t, diff, 500*time.Millisecond)        // want "assert.LessOrEqual compares wall-clock duration"
	assert.Greater(t, time.Second, elapsed)                  // want "assert.Greater compares wall-clock duration"
	assert.GreaterOrEqual(t, time.Since(start), time.Second) // want "assert.GreaterOrEqual compares wall-clock duration"

	req := require.New(t)
	req.Less(time.Since(start), time.Second)                       // want "require.Less compares wall-clock duration"
	req.GreaterOrEqualf(elapsed, time.Millisecond, "too fast")     // want "require.GreaterOrEqualf compares wall-clock duration"
	(*assert.Assertions).Less(assert.New(t), elapsed, time.Second) // want "assert.Less compares wall-clock duration"

	// Table-driven range loop with duration assertion is NOT a polling loop.
	for _, limit := range []time.Duration{time.Second} {
		if time.Since(start) > limit { // want "wall-clock duration comparison in Test function"
			t.Fail()
		}
	}

	// Counted trial loop that aborts with t.Fatal is NOT a polling loop.
	for i := 0; i < 5; i++ {
		if time.Since(start) > 50*time.Millisecond { // want "wall-clock duration comparison in Test function"
			t.Fatal("trial too slow")
		}
	}

	// Counted timing loop is NOT a polling loop.
	for i := 0; time.Since(start) < time.Second; i++ { // want "wall-clock duration comparison in Test function"
		doWork()
	}

	// Geometric trial loop with timeout abort is NOT a polling loop.
	for size := 1; size <= 64; size *= 2 {
		if time.Since(start) > time.Second { // want "wall-clock duration comparison in Test function"
			t.Fatal("trial too slow")
		}
	}

	// Stored closure invoked after wall-clock assignment still reports.
	var lateDur time.Duration
	checkLate := func() {
		assert.Less(t, lateDur, time.Second) // want "assert.Less compares wall-clock duration"
	}
	lateDur = time.Since(start)
	checkLate()
	lateDur = time.Second

	// Direct deferred testify duration comparison is reported.
	defer assert.Less(t, time.Since(start), time.Second) // want "assert.Less compares wall-clock duration"

	// Nested closure defer runs before the closure returns to its caller.
	innerDeferDur := time.Second
	func() {
		defer func() { innerDeferDur = time.Since(start) }()
	}()
	assert.Less(t, innerDeferDur, time.Second) // want "assert.Less compares wall-clock duration"

	// Conditional closure overwrite does not erase incoming wall-clock origin on untaken branch.
	condClosureDur := time.Since(start)
	maybeReset := func() {}
	if ready() {
		maybeReset = func() { condClosureDur = time.Second }
	}
	maybeReset()
	assert.Less(t, condClosureDur, time.Second) // want "assert.Less compares wall-clock duration"

	// Goroutine writing a wall-clock duration propagates to later observations.
	asyncDur := time.Second
	done := make(chan struct{})
	go func() {
		asyncDur = time.Since(start)
		close(done)
	}()
	<-done
	assert.Less(t, asyncDur, time.Second) // want "assert.Less compares wall-clock duration"

	// Parallel subtest suspends until parent returns, so it cannot clear parent wall-clock origins.
	parDur := time.Since(start)
	t.Run("parallel", func(t *testing.T) {
		t.Parallel()
		parDur = time.Second
	})
	assert.Less(t, parDur, time.Second) // want "assert.Less compares wall-clock duration"

	// Nested uncalled closures (such as nested t.Cleanup) are still checked,
	// including wall-clock durations assigned after registering the inner cleanup.
	t.Cleanup(func() {
		cleanupDur := time.Second
		t.Cleanup(func() {
			rdebug.SetMemoryLimit(100)              // want "debug.SetMemoryLimit changes the process-wide memory limit in a Test function"
			assert.Less(t, cleanupDur, time.Second) // want "assert.Less compares wall-clock duration"
		})
		cleanupDur = time.Since(start)
	})

	// Continue-only and partial-continue loops preserve wall-clock writes to post-loop code.
	contDur := time.Second
	for range 1 {
		contDur = time.Since(start)
		continue
	}
	assert.Less(t, contDur, time.Second) // want "assert.Less compares wall-clock duration"

	partialCont := time.Second
	for range 3 {
		partialCont = time.Since(start)
		if ready() {
			continue
		}
		partialCont = time.Second
	}
	assert.Less(t, partialCont, time.Second) // want "assert.Less compares wall-clock duration"

	// ForStmt.Post runs on continue, so wall-clock writes in Post taint subsequent code.
	postContDur := time.Second
	for ; ready(); postContDur = time.Since(start) {
		continue
	}
	assert.Less(t, postContDur, time.Second) // want "assert.Less compares wall-clock duration"

	// ForStmt.Post assertion reachable on continue reports even when fall-through clears the variable.
	postAssertDur := time.Second
	for ; ready(); assert.Less(t, postAssertDur, time.Second) { // want "assert.Less compares wall-clock duration"
		postAssertDur = time.Since(start)
		if ready() {
			continue
		}
		postAssertDur = time.Second
	}

	// Composite array and keyed slice literals with 1 initializer element still iterate multiple times.
	arrRangeDur := time.Second
	for range [2]int{0} {
		assert.Less(t, arrRangeDur, time.Second) // want "assert.Less compares wall-clock duration"
		arrRangeDur = time.Since(start)
	}
	keyedRangeDur := time.Second
	for range []int{9: 0} {
		assert.Less(t, keyedRangeDur, time.Second) // want "assert.Less compares wall-clock duration"
		keyedRangeDur = time.Since(start)
	}

	// Loop-entry non-literal callee stays possible on the first iteration even after a later literal assignment.
	loopCalleeDur := time.Since(start)
	loopFn := doWork
	for range 2 {
		loopFn()
		assert.Less(t, loopCalleeDur, time.Second) // want "assert.Less compares wall-clock duration"
		loopFn = func() { loopCalleeDur = time.Second }
	}

	// Cleanup registered inside an immediately invoked closure observes later parent wall-clock writes.
	iifeCleanupDur := time.Second
	func() {
		t.Cleanup(func() {
			assert.Less(t, iifeCleanupDur, time.Second) // want "assert.Less compares wall-clock duration"
		})
	}()
	iifeCleanupDur = time.Since(start)

	// Method-expression (*testing.T).Cleanup still inspects its callback.
	(*testing.T).Cleanup(t, func() {
		rdebug.SetMemoryLimit(100) // want "debug.SetMemoryLimit changes the process-wide memory limit in a Test function"
	})

	// Cleanup registered inside a conditionally invoked closure does not unconditionally clear incoming origins.
	condCleanDur := time.Since(start)
	t.Cleanup(func() {
		assert.Less(t, condCleanDur, time.Second) // want "assert.Less compares wall-clock duration"
	})
	regCondReset := func() {
		t.Cleanup(func() { condCleanDur = time.Second })
	}
	if ready() {
		regCondReset()
	}

	// Cleanup registered through an aliased non-root subtest attaches to that subtest's scope.
	aliasSubDur := time.Second
	t.Run("alias-outer", func(t *testing.T) {
		outerT := t
		t.Run("alias-inner", func(t *testing.T) {
			outerT.Cleanup(func() {
				assert.Less(outerT, aliasSubDur, time.Second) // want "assert.Less compares wall-clock duration"
			})
		})
		aliasSubDur = time.Since(start)
	})
	aliasSubDur = time.Second

	// Nested cleanup registered inside a conditionally registered cleanup stays conditional.
	nestedCondDur := time.Since(start)
	t.Cleanup(func() {
		assert.Less(t, nestedCondDur, time.Second) // want "assert.Less compares wall-clock duration"
	})
	if ready() {
		t.Cleanup(func() {
			t.Cleanup(func() { nestedCondDur = time.Second })
		})
	}

	// Finite repeated defer registrations all run in LIFO order (two swaps keep a measured).
	swapA, swapB := time.Since(start), time.Second
	swap := func() { swapA, swapB = swapB, swapA }
	func() {
		defer swap()
		defer swap()
	}()
	assert.Less(t, swapA, time.Second) // want "assert.Less compares wall-clock duration"

	// Self-re-registering cleanup terminates without hanging analysis.
	var retryCleanup func()
	retryCleanup = func() {
		if ready() {
			t.Cleanup(retryCleanup)
		}
	}
	t.Cleanup(retryCleanup)

	// Goto transfers wall-clock state to the target label.
	gotoDur := time.Since(start)
	goto checkGoto
checkGoto:
	assert.Less(t, gotoDur, time.Second) // want "assert.Less compares wall-clock duration"

	// Conditional defer does not clear an incoming wall-clock origin on the untaken branch.
	condDeferDur := time.Since(start)
	func() {
		if ready() {
			defer func() { condDeferDur = time.Second }()
		}
	}()
	assert.Less(t, condDeferDur, time.Second) // want "assert.Less compares wall-clock duration"

	// Ordering assertion inside a deferred closure reached on both return and fall-through exits still reports.
	singleDeferDiag := time.Since(start)
	func() {
		defer func() {
			assert.Less(t, singleDeferDiag, time.Second) // want "assert.Less compares wall-clock duration"
		}()
		if ready() {
			return
		}
	}()

	// Non-literal initial callee preserves incoming wall-clock origin when conditionally overwritten.
	nonLitDur := time.Since(start)
	maybeNonLit := doWork
	if ready() {
		maybeNonLit = func() { nonLitDur = time.Second }
	}
	maybeNonLit()
	assert.Less(t, nonLitDur, time.Second) // want "assert.Less compares wall-clock duration"

	// Passing elapsed duration into an anonymous function preserves its wall-clock origin.
	func(d time.Duration) {
		assert.Less(t, d, time.Second) // want "assert.Less compares wall-clock duration"
	}(time.Since(start))

	// Deferred anonymous function arguments are evaluated at defer registration time.
	defArgDur := time.Since(start)
	func() {
		defer func(d time.Duration) {
			assert.Less(t, d, time.Second) // want "assert.Less compares wall-clock duration"
		}(defArgDur)
		defArgDur = time.Second
	}()

	// Call arguments are evaluated left-to-right, so a later argument resetting
	// the source variable does not erase an earlier argument's wall-clock origin.
	orderedDeferDur := time.Since(start)
	func() {
		defer func(a time.Duration, _ bool) {
			assert.Less(t, a, time.Second) // want "assert.Less compares wall-clock duration"
		}(orderedDeferDur.Abs(), func() bool {
			orderedDeferDur = time.Second
			return true
		}())
	}()
	orderedGoDur := time.Since(start)
	go func(a time.Duration, _ bool) {
		assert.Less(t, a, time.Second) // want "assert.Less compares wall-clock duration"
	}(orderedGoDur.Abs(), func() bool {
		orderedGoDur = time.Second
		return true
	}())
	orderedDirectDur := time.Since(start)
	func(a time.Duration, _ bool) {
		assert.Less(t, a, time.Second) // want "assert.Less compares wall-clock duration"
	}(orderedDirectDur.Abs(), func() bool {
		orderedDirectDur = time.Second
		return true
	}())

	// Short-circuit && and || right-hand operands may be skipped, so overwrites there are conditional.
	scAndDur := time.Since(start)
	_ = ready() && func() bool {
		scAndDur = time.Second
		return true
	}()
	assert.Less(t, scAndDur, time.Second) // want "assert.Less compares wall-clock duration"

	scOrDur := time.Since(start)
	_ = ready() || func() bool {
		scOrDur = time.Second
		return true
	}()
	assert.Less(t, scOrDur, time.Second) // want "assert.Less compares wall-clock duration"

	// Post-t.Parallel() wall-clock writes are visible to parent t.Cleanup (which runs after subtests).
	parCleanupDur := time.Second
	t.Cleanup(func() {
		assert.Less(t, parCleanupDur, time.Second) // want "assert.Less compares wall-clock duration"
	})
	t.Run("par-cleanup-write", func(t *testing.T) {
		t.Parallel()
		parCleanupDur = time.Since(start)
	})

	// A descendant parallel subtest started before its enclosing subtest calls
	// t.Parallel() still finishes before root t.Cleanup.
	nestedParCleanupDur := time.Second
	t.Cleanup(func() {
		assert.Less(t, nestedParCleanupDur, time.Second) // want "assert.Less compares wall-clock duration"
	})
	t.Run("outer-late-par", func(t *testing.T) {
		t.Run("inner-early-par", func(t *testing.T) {
			t.Parallel()
			nestedParCleanupDur = time.Since(start)
		})
		t.Parallel()
	})

	// Parallel subtest calling t.Parallel() through an immediately invoked closure still suspends.
	iifeParDur := time.Since(start)
	t.Run("iife-parallel", func(t *testing.T) {
		func() { t.Parallel() }()
		iifeParDur = time.Second
	})
	assert.Less(t, iifeParDur, time.Second) // want "assert.Less compares wall-clock duration"

	// An early return in a helper before t.Parallel() leaves the subtest synchronous on that path.
	helperRetParDur := time.Second
	t.Run("helper-ret-parallel", func(t *testing.T) {
		func() {
			if ready() {
				return
			}
			t.Parallel()
		}()
		helperRetParDur = time.Since(start)
	})
	assert.Less(t, helperRetParDur, time.Second) // want "assert.Less compares wall-clock duration"

	// Zero-iteration loop cannot clear an incoming wall-clock origin.
	maybeCleared := time.Since(start)
	for range []int{} {
		maybeCleared = time.Second
	}
	assert.Less(t, maybeCleared, time.Second) // want "assert.Less compares wall-clock duration"

	// Subtest and goroutine bodies inside Test* are still checked.
	t.Run("subtest", func(t *testing.T) {
		subStart := time.Now()
		assert.Less(t, time.Since(subStart), time.Second) // want "assert.Less compares wall-clock duration"
	})
	go func() {
		gStart := time.Now()
		if time.Since(gStart) > time.Second { // want "wall-clock duration comparison in Test function"
			doWork()
		}
	}()
}

func TestFixedTimestampMathIsAllowed(t *testing.T) {
	t1 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	t2 := time.Date(2025, 1, 1, 0, 1, 0, 0, time.UTC)
	d := t2.Sub(t1)
	if d > time.Second {
		_ = d
	}
	assert.Less(t, t2.Sub(t1), 2*time.Minute)

	parsed1, _ := time.Parse(time.RFC3339, "2025-01-01T00:00:00Z")
	parsed2, _ := time.Parse(time.RFC3339, "2025-01-01T00:05:00Z")
	assert.Greater(t, parsed2.Sub(parsed1), time.Minute)
	// Exact equality check is not an ordering comparison.
	start := time.Now()
	assert.Equal(t, time.Duration(0), time.Since(start))

	// Overwriting a wall-clock variable with a deterministic value clears its origin.
	reused := time.Since(start)
	t.Log(reused)
	reused = time.Second
	assert.Less(t, reused, 2*time.Second)

	// Earlier deterministic comparison before a later timing assignment is allowed.
	ordered := time.Second
	assert.Less(t, ordered, 2*time.Second)
	ordered = time.Since(start)
	t.Log(ordered)

	// Overwriting a time.Now variable with a fixed timestamp clears its origin.
	ts := time.Now()
	ts = t1
	if t2.Sub(ts) > time.Second {
		doWork()
	}

	// Offset and truncated timestamps produce fixture or calendar anchors.
	future := time.Now().Add(time.Hour)
	if t2.Sub(future) > time.Second || future.Sub(t2) > time.Second {
		doWork()
	}
	midnight := time.Now().Truncate(24 * time.Hour)
	assert.LessOrEqual(t, t2.Sub(midnight), 30*24*time.Hour)
	quantized := time.Now().UTC().Truncate(time.Microsecond)
	assert.Less(t, t2.Sub(quantized), time.Hour)

	// Deferred closure writes do not affect earlier deterministic comparisons.
	deferDur := time.Second
	defer func() { deferDur = time.Since(start) }()
	assert.Less(t, deferDur, 2*time.Second)

	// Loop-body overwrite before back edge does not taint the next iteration.
	loopDur := time.Second
	for range 2 {
		assert.Less(t, loopDur, 2*time.Second)
		loopDur = time.Since(start)
		loopDur = time.Second
	}

	// Returning branch assigning wall-clock duration does not taint later deterministic code.
	retDur := time.Second
	if ready() {
		retDur = time.Since(start)
		return
	}
	assert.Less(t, retDur, 2*time.Second)

	// Synchronous subtest defer resetting elapsed duration runs before parent continues.
	subReset := time.Since(start)
	t.Run("sync-defer-reset", func(t *testing.T) {
		defer func() { subReset = time.Second }()
	})
	assert.Less(t, subReset, 2*time.Second)

	// Resetting a measured duration before t.Parallel() completes synchronously before parent resumes.
	preParReset := time.Since(start)
	t.Run("pre-parallel-reset", func(t *testing.T) {
		preParReset = time.Second
		t.Parallel()
	})
	assert.Less(t, preParReset, 2*time.Second)

	// Wall-clock assignment after t.Parallel() does not run until after the parent body returns.
	postParWrite := time.Second
	t.Run("post-parallel-write", func(t *testing.T) {
		t.Parallel()
		postParWrite = time.Since(start)
	})
	assert.Less(t, postParWrite, 2*time.Second)

	// A parallel subtest that does not write a captured variable does not resurrect its pre-reset origin in parent cleanup.
	emptyParDur := time.Since(start)
	t.Cleanup(func() {
		assert.Less(t, emptyParDur, 2*time.Second)
	})
	t.Run("empty-parallel", func(t *testing.T) {
		t.Parallel()
	})
	emptyParDur = time.Second

	// An outer parallel subtest's t.Cleanup resetting a variable written by an
	// inner parallel subtest clears the wall-clock origin before root t.Cleanup.
	nestedCleanupResetDur := time.Second
	t.Cleanup(func() {
		assert.Less(t, nestedCleanupResetDur, 2*time.Second)
	})
	t.Run("outer-par-cleanup-reset", func(t *testing.T) {
		t.Run("inner-par-write", func(t *testing.T) {
			t.Parallel()
			nestedCleanupResetDur = time.Since(start)
		})
		t.Parallel()
		t.Cleanup(func() {
			nestedCleanupResetDur = time.Second
		})
	})

	// Subtest-local straight-line single-iteration bound does not trigger back-edge taint.
	t.Run("subtest-single-iter", func(t *testing.T) {
		var subOne int
		subOne = 1
		d := time.Second
		for range subOne {
			assert.Less(t, d, 2*time.Second)
			d = time.Since(start)
		}
	})

	// Never-invoked closure containing t.Parallel() does not mark a synchronous subtest suspended.
	uncalledParReset := time.Since(start)
	t.Run("uncalled-parallel", func(t *testing.T) {
		f := func() { t.Parallel() }
		_ = f
		uncalledParReset = time.Second
	})
	assert.Less(t, uncalledParReset, 2*time.Second)

	// Cleanup runs at test exit after unconditional overwrite to a constant duration.
	cleanupReset := time.Since(start)
	t.Cleanup(func() {
		assert.Less(t, cleanupReset, 2*time.Second)
	})
	cleanupReset = time.Second

	// Repeated cleanup registrations (one conditional, one unconditional) both run.
	repCleanDur := time.Since(start)
	t.Cleanup(func() {
		assert.Less(t, repCleanDur, 2*time.Second)
	})
	resetRep := func() { repCleanDur = time.Second }
	t.Cleanup(resetRep)
	if ready() {
		t.Cleanup(resetRep)
	}

	// Reusing a helper callback as a t.Run subtest clears stale parameter aliases from prior direct calls.
	reusedSubDur := time.Since(start)
	subCB := func(inner *testing.T) {
		inner.Cleanup(func() { reusedSubDur = time.Second })
	}
	subCB(t)
	reusedSubDur = time.Since(start)
	t.Run("reused-subtest-cb", subCB)
	assert.Less(t, reusedSubDur, 2*time.Second)

	// Guaranteed-nonempty loop overwriting elapsed duration clears it for subsequent code.
	nonEmptyDur := time.Since(start)
	for range 1 {
		nonEmptyDur = time.Second
	}
	assert.Less(t, nonEmptyDur, 2*time.Second)

	// Single-iteration loops have no back edge, so a post-assertion write does not taint them.
	singleIterDur := time.Second
	for range 1 {
		assert.Less(t, singleIterDur, 2*time.Second)
		singleIterDur = time.Since(start)
	}
	singleForDur := time.Second
	for i := 0; i < 1; i++ {
		assert.Less(t, singleForDur, 2*time.Second)
		singleForDur = time.Since(start)
	}

	// Switch break inside a loop exits the switch, not the loop.
	switchLoopDur := time.Since(start)
	for {
		switch {
		default:
			break
		}
		switchLoopDur = time.Second
		break
	}
	assert.Less(t, switchLoopDur, 2*time.Second)
}

func TestPollingLoopsAreAllowed(t *testing.T) {
	start := time.Now()
	for time.Since(start) < 2*time.Second {
		if ready() {
			break
		}
	}
	for ; time.Since(start) < 5*time.Second; doWork() {
		if ready() {
			break
		}
	}
	for pollStart := time.Now(); time.Since(pollStart) < 5*time.Second; doWork() {
		if ready() {
			break
		}
	}
	for {
		if ready() {
			break
		}
		if time.Since(start) > 2*time.Second {
			break
		}
	}
	for !ready() {
		if time.Since(start) >= 2*time.Second {
			return
		}
	}
	for !ready() {
		if time.Since(start) > 5*time.Second {
			t.Fatal("timed out")
		}
	}
	for !ready() {
		if time.Since(start) > 5*time.Second {
			require.FailNow(t, "timed out")
		}
	}
	for {
		if ready() {
			break
		}
		if time.Since(start) > 5*time.Second {
			panic("timed out")
		}
	}
	for ; !ready(); doWork() {
		if time.Since(start) > 5*time.Second {
			t.Fatal("timed out")
		}
	}
	for attempt := 1; ; attempt++ {
		if ready() {
			break
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("timed out after %d attempts", attempt)
		}
	}
	require.Eventually(t, func() bool {
		return time.Since(start) >= 300*time.Millisecond
	}, 5*time.Second, 50*time.Millisecond)
	namedPoll := func() bool {
		return time.Since(start) >= 300*time.Millisecond
	}
	require.Eventually(t, namedPoll, 5*time.Second, 50*time.Millisecond)
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		if time.Since(start) < 100*time.Millisecond {
			doWork()
		}
		assert.Less(c, time.Since(start), 2*time.Second)
	}, 5*time.Second, 50*time.Millisecond)
	assert.Never(t, func() bool {
		return time.Since(start) > 10*time.Second
	}, 2*time.Second, 50*time.Millisecond)
}

// --- Rule 2: Process-global allocation and memory probes ---

func TestMemoryAndAllocProbes(t *testing.T) {
	_ = testing.AllocsPerRun(10, doWork) // want "testing.AllocsPerRun probes process-global allocations or memory"
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	var gc rdebug.GCStats
	rdebug.ReadGCStats(&gc) // want "debug.ReadGCStats probes process-global allocations or memory"
	prev := rdebug.SetMemoryLimit(-1)
	rdebug.SetMemoryLimit(prev) // want "debug.SetMemoryLimit changes the process-wide memory limit in a Test function"
	rdebug.SetMemoryLimit(0)    // want "debug.SetMemoryLimit changes the process-wide memory limit in a Test function"
	rdebug.SetMemoryLimit(100)  // want "debug.SetMemoryLimit changes the process-wide memory limit in a Test function"
	_ = growthtest.Allocs(3)    // want "growthtest.Allocs probes process-global allocations in a Test function"
	_ = growthtest.Fastest(3)   // want "growthtest.Fastest measures wall-clock duration in a Test function"
}

// --- Rule 3: Env-gated scale drills disguised as Test* ---

func TestScaleInsert(t *testing.T) { // want "TestScaleInsert looks like an env-gated scale or performance drill"
	if os.Getenv("RUN_SCALE") == "" {
		t.Skip("set RUN_SCALE=1")
	}
	doWork()
}

func TestPerfLookupEnv(t *testing.T) { // want "TestPerfLookupEnv looks like an env-gated scale or performance drill"
	if _, ok := os.LookupEnv("RUN_PERF"); !ok {
		t.Skipf("skipping %s", "perf")
	}
	doWork()
}

func TestScaleTBSkip(t *testing.T) { // want "TestScaleTBSkip looks like an env-gated scale or performance drill"
	var tb testing.TB = t
	flag := os.Getenv("RUN_SCALE")
	if flag == "" {
		tb.Skip("skip via testing.TB")
	}
	doWork()
}

func TestStressTimed(t *testing.T) { // want "TestStressTimed measures wall-clock duration in a scale or performance Test function"
	start := time.Now()
	doWork()
	t.Log(time.Since(start))
}

func TestPerfSubTimed(t *testing.T) { // want "TestPerfSubTimed measures wall-clock duration in a scale or performance Test function"
	start := time.Now()
	doWork()
	t.Log(time.Now().Sub(start))
}

func TestBenchQuery(t *testing.T) { // want "TestBenchQuery looks like an env-gated scale or performance drill"
	if os.Getenv("BENCH") == "" {
		t.SkipNow()
	}
	doWork()
}

func TestSoakConnections(t *testing.T) { // want "TestSoakConnections measures wall-clock duration"
	start := time.Now()
	t.Log(time.Since(start))
}

func TestLoadDrill(t *testing.T) { // want "TestLoadDrill looks like an env-gated scale or performance drill"
	if os.Getenv("DRILL") == "" {
		t.Skip("drill disabled")
	}
}

// Negative cases for Rule 3: false-friend names, unlinked env/skip, or polling-only time.Since.
func TestPerformUpdate(t *testing.T) {
	if os.Getenv("RUN_UPDATE") == "" {
		t.Skip("env not set")
	}
	start := time.Now()
	t.Log(time.Since(start))
}

func TestWorkbenchEnv(t *testing.T) {
	if os.Getenv("WORKBENCH") == "" {
		t.Skip("not set")
	}
}

func TestDrillDownNavigation(t *testing.T) {
	doWork()
}

func TestScaleUnitLogic(t *testing.T) {
	if os.Getenv("SOME_FLAG") == "" {
		doWork()
	}
}

func TestScaleUnrelatedEnvAndSkip(t *testing.T) {
	_ = os.Getenv("HOME")
	if testing.Short() {
		t.Skip("short")
	}
	if msg := os.Getenv("SKIP_MSG"); testing.Short() {
		t.Skip(msg)
	}
}

func TestScaleOverwrittenEnvFlag(t *testing.T) {
	flag := os.Getenv("RUN_SCALE") == ""
	flag = testing.Short()
	if flag {
		t.Skip("short")
	}
}

func TestScaleDownWaitsForDrain(t *testing.T) {
	start := time.Now()
	for time.Since(start) < time.Second {
		if ready() {
			break
		}
	}
}

// --- Rule 4: Large-N seeding loops and SQL generators ---

func TestLargeSeedingLoops(t *testing.T) {
	for range 1000 { // want "range over 1000 in a Test function"
		doWork()
	}
	const seedCount = 5000
	for i := range seedCount { // want "range over 5000 in a Test function"
		_ = i
	}
	localN := 10000
	for range localN { // want "range over 10000 in a Test function"
		doWork()
	}
	for i := 0; i < localN; i++ { // want "loop runs 10000 iterations in a Test function"
		_ = i
	}
	const datasetSize = 50000
	for range datasetSize { // want "range over 50000 in a Test function"
		doWork()
	}
	for range 1 << 20 { // want "range over 1048576 in a Test function"
		doWork()
	}
	for i := 0; i < 2500; i++ { // want "loop runs 2500 iterations in a Test function"
		_ = i
	}
	for i := 0; 5000 > i; i++ { // want "loop runs 5000 iterations in a Test function"
		_ = i
	}
	const rowLimit = 1000
	for i := 0; rowLimit > i; i++ { // want "loop runs 1000 iterations in a Test function"
		_ = i
	}
	for i := 0; i < 2000; i = i + 2 { // want "loop runs 1000 iterations in a Test function"
		_ = i
	}
	for i := 1; i <= 1000; i++ { // want "loop runs 1000 iterations in a Test function"
		_ = i
	}
	for i := 2000; i > 0; i-- { // want "loop runs 2000 iterations in a Test function"
		_ = i
	}
	for i := 3000; i > 0; i -= 2 { // want "loop runs 1500 iterations in a Test function"
		_ = i
	}
	k := 0
	for ; k < 5000; k++ { // want "loop runs 5000 iterations in a Test function"
		_ = k
	}
	m := 0
	for ; m < 5000; m = m + 1 { // want "loop runs 5000 iterations in a Test function"
		_ = m
	}
	var z int
	for ; z < 1000; z++ { // want "loop runs 1000 iterations in a Test function"
		_ = z
	}
	const rowCount = 4096
	for range rowCount { // want "range over 4096 in a Test function"
		doWork()
	}
	t.Run("subtest-var-bound", func(t *testing.T) {
		var subN int
		subN = 5000
		for range subN { // want "range over 5000 in a Test function"
			doWork()
		}
	})
	frame := image.NewNRGBA(image.Rect(0, 0, 5000, 2))
	for x := range 5000 { // want "range over 5000 in a Test function"
		frame.Set(x, 0, color.NRGBA{A: 255})
		doWork()
	}
	for x := range 70000 { // want "range over 70000 in a Test function"
		frame.Set(x, 0, color.NRGBA{A: 255})
	}
}

func TestSmallAndByteSizeLoopsAllowed(t *testing.T) {
	for range 999 {
		doWork()
	}
	for i := 0; i < 500; i++ {
		_ = i
	}
	// Starts near the bound: only 10 iterations.
	for i := 990; i < 1000; i++ {
		_ = i
	}
	// Init outside loop near bound: only 10 iterations.
	k := 4990
	for ; k < 5000; k++ {
		_ = k
	}
	// Mutated before loop: entry value is not proven to be 0.
	p := 0
	p += 4990
	for ; p < 5000; p++ {
		_ = p
	}
	// Overwritten by a range variable before loop: not proven to still be 5000.
	rn := 5000
	for rn = range 10 {
		_ = rn
	}
	for range rn {
		doWork()
	}
	// Assigned after loop: zero-valued loop runs 0 iterations.
	var lateN int
	for range lateN {
		doWork()
	}
	lateN = 5000
	_ = lateN
	// Guaranteed first-iteration exits run once despite large nominal bound.
	for range 5000 {
		doWork()
		break
	}
	for i := 0; i < 5000; i++ {
		_ = i
		break
	}
	// Compound init in for header is not a direct assignment to 1.
	c := 4990
	for c += 1; c < 5000; c++ {
		_ = c
	}
	// Mutated inside loop body: runs only 10 iterations.
	for i := 0; i < 5000; i++ {
		i += 499
	}
	// Geometric loop: only 17 iterations.
	for size := 1; size <= 65536; size *= 2 {
		_ = size
	}
	// Strided loop: ceil(4000 / 512) = 8 iterations (non-power-of-two bound).
	for off := 0; off < 4000; off += 512 {
		_ = off
	}
	// Byte/size allocations and power-of-two byte loops.
	buf := make([]byte, 4096)
	for i := range 4096 {
		buf[i] = byte(i)
	}
	for i := 1; i < 4096; i++ {
		buf[i] = byte(i)
	}
	bigBuf := make([]byte, 1<<20)
	for i := range 1 << 20 {
		bigBuf[i] = byte(i)
	}
	for i := 0; i < 1<<12; i++ {
		_ = i
	}
	for i := 0; i < 4*1024; i++ {
		_ = i
	}
	const bufSize = 5000
	for range bufSize {
		doWork()
	}
	// Pure stdlib pixel-buffer initialization loops up to maxUncheckedPowerOfTwo.
	frame := image.NewNRGBA(image.Rect(0, 0, 5000, 2))
	for x := range 5000 {
		frame.Set(x, 0, color.NRGBA{R: uint8(x % 255), A: 255})
	}
}

func TestSQLGenerators(t *testing.T) {
	execSQL(`INSERT INTO docs SELECT i FROM generate_series(1, 1000) i`)                                                   // want "SQL generate_series generates 1000 rows in a Test function"
	execSQL(`INSERT INTO docs SELECT i FROM generate_series(1,10000) i`)                                                   // want "SQL generate_series generates 10000 rows in a Test function"
	execSQL(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x < 4096) SELECT x FROM n`)               // want "SQL WITH RECURSIVE generates 4096 rows in a Test function"
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 1000) SELECT x FROM n`)                // want "SQL WITH RECURSIVE generates 1000 rows in a Test function"
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x <= 1000) SELECT x FROM n`)               // want "SQL WITH RECURSIVE generates 1001 rows in a Test function"
	execSQL(`WITH RECURSIVE n AS (SELECT 1 AS x UNION ALL SELECT x+1 FROM n WHERE x < 5000) SELECT x FROM n`)              // want "SQL WITH RECURSIVE generates 5000 rows in a Test function"
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+2 FROM n WHERE x < 2000) SELECT x FROM n`)                // want "SQL WITH RECURSIVE generates 1001 rows in a Test function"
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 2000 LIMIT 1500) SELECT x FROM n`)     // want "SQL WITH RECURSIVE generates 1500 rows in a Test function"
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 10 OR x < 5000) SELECT x FROM n`)      // want "SQL WITH RECURSIVE generates 5000 rows in a Test function"
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 5000) SELECT count(*) FROM n LIMIT 1`) // want "SQL WITH RECURSIVE generates 5000 rows in a Test function"
	execSQL("WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n) " +                                             // want "SQL WITH RECURSIVE generates 2000 rows in a Test function"
		"SELECT x FROM n LIMIT 2000")
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n) INSERT INTO docs SELECT x FROM n LIMIT 5000 RETURNING id`)        // want "SQL WITH RECURSIVE generates 5000 rows in a Test function"
	execSQL(`WITH RECURSIVE "n"(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM "n" WHERE x < 5000) SELECT x FROM "n"`)                            // want "SQL WITH RECURSIVE generates 5000 rows in a Test function"
	execSQL(`WITH RECURSIVE n AS (SELECT 1 AS "x" UNION ALL SELECT x+1 FROM n WHERE x < 5000) SELECT x FROM n`)                              // want "SQL WITH RECURSIVE generates 5000 rows in a Test function"
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x > 0 AND x < 5000) SELECT x FROM n`)                        // want "SQL WITH RECURSIVE generates 5000 rows in a Test function"
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x >= 1 AND x < 5000) SELECT x FROM n`)                       // want "SQL WITH RECURSIVE generates 5000 rows in a Test function"
	execSQL(`WITH RECURSIVE n(x, y) AS (SELECT 1, 0 UNION ALL SELECT x+1, (SELECT 1 FROM t LIMIT 1) FROM n WHERE x < 5000) SELECT x FROM n`) // want "SQL WITH RECURSIVE generates 5000 rows in a Test function"
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n) SELECT (SELECT 1 FROM t LIMIT 1), x FROM n LIMIT 2000`)           // want "SQL WITH RECURSIVE generates 2000 rows in a Test function"

	// Local const reported once at declaration, not at call sites.
	const localSeedSQL = `INSERT INTO docs SELECT i FROM generate_series(1, 5000) i` // want "SQL generate_series generates 5000 rows in a Test function"
	execSQL(localSeedSQL)
	execSQL(localSeedSQL)

	// Package-level const reported once per test even when used twice.
	execSQL(pkgSeedSQL) // want "SQL generate_series generates 5000 rows in a Test function"
	execSQL(pkgSeedSQL)

	// Small SQL generators, stepped/geometric/arithmetic CTEs, LIMIT caps, and masked strings/identifiers are allowed.
	execSQL(`INSERT INTO docs SELECT i FROM generate_series(1, 500) i`)
	execSQL(`INSERT INTO docs SELECT i FROM generate_series(1, 2000, 10) i`)
	execSQL(`SELECT 'generate_series(1, 5000)'`)
	execSQL(`SELECT E'it\'s generate_series(1, 5000)'`)
	execSQL(`SELECT "generate_series(1, 5000)" FROM docs`)
	execSQL(`WITH RECURSIVE n(x) AS (VALUES(1) UNION ALL SELECT x+1 FROM n WHERE x < 999) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+100 FROM n WHERE x < 1000) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 1000 / 100) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE (x < 5000) AND x < 10) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 10 AND (x < 20 OR x < 5000)) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n) SELECT x FROM n LIMIT 5000 / 1000`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x*2 FROM n WHERE x < 5000) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 10 LIMIT 5000) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE ids(id) AS (SELECT 40001 UNION ALL SELECT id+1 FROM ids WHERE id < 40010) SELECT id FROM ids`)
	execSQL(`WITH RECURSIVE a(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM a WHERE x < 10) SELECT x FROM a; WITH RECURSIVE b(y) AS (SELECT 40001 UNION ALL SELECT y+1 FROM b WHERE y < 40010) SELECT y FROM b`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 5) SELECT x FROM n; SELECT * FROM big WHERE id < 5000`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 5000 AND x != 10) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 5000 AND x <> 17) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 5000 AND x = 1) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 5000 AND x > 10) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 5000 AND 10 < x) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 5000 AND "x" > 10) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x, y) AS (SELECT 1, 1 UNION ALL SELECT x+1, y+1 FROM n WHERE x < 5000 AND y < 5) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x, enabled) AS (SELECT 1, false UNION ALL SELECT x+1, enabled FROM n WHERE x < 5000 AND "enabled") SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x, y) AS (SELECT 1, 5000 UNION ALL SELECT y+1, y+1 FROM n WHERE y < 5000) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n("X", x) AS (SELECT 1, 5000 UNION ALL SELECT x+1, x+1 FROM n WHERE x < 5000) SELECT * FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n JOIN cap ON n.x = cap.x WHERE x < 5000) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n) SELECT x FROM n LIMIT 5000e-3`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1e4 UNION ALL SELECT x+1 FROM n WHERE x < 5000) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE seed(x) AS (SELECT 1), copy(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seed WHERE x < 5000) SELECT x FROM copy`)
	execSQL(`WITH RECURSIVE seed(x) AS (SELECT 1), n(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM seed AS n WHERE x < 5000) SELECT x FROM n`)
	execSQL(`WITH RECURSIVE n(x) AS (SELECT 1), "N"(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM n WHERE x < 5000) SELECT x FROM "N"`)
	execSQL(`WITH RECURSIVE anc AS (SELECT id, parent_id FROM nodes WHERE parent_id IS NULL UNION ALL SELECT n.id, n.parent_id FROM nodes n JOIN anc a ON n.parent_id = a.id) SELECT * FROM anc WHERE created_at < 1700000000 LIMIT 1000`)
}

// --- Exemptions: synctest.Test bubbles, Benchmark*, Fuzz*, TestMain, helpers, methods ---

func TestExemptInsideSynctestBubble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		doWork()
		if time.Since(start) > time.Second {
			t.Fail()
		}
		assert.Less(t, time.Since(start), time.Second)
		// Non-clock checks still apply inside a synctest bubble.
		_ = testing.AllocsPerRun(10, doWork) // want "testing.AllocsPerRun probes process-global allocations or memory"
		for range 5000 {                     // want "range over 5000 in a Test function"
			doWork()
		}
		execSQL(`SELECT i FROM generate_series(1, 5000) i`) // want "SQL generate_series generates 5000 rows in a Test function"
	})

	// Fake-clock duration assigned inside a bubble and asserted outside is deterministic.
	var bubbleElapsed time.Duration
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		doWork()
		bubbleElapsed = time.Since(start)
	})
	assert.Less(t, bubbleElapsed, 2*time.Second)

	// Named bubble callback only clears captured wall-clock origin when invoked.
	outerStart := time.Now()
	outerElapsed := time.Since(outerStart)
	namedBubble := func(t *testing.T) {
		s := time.Now()
		outerElapsed = time.Since(s)
	}
	assert.Less(t, outerElapsed, 2*time.Second) // want "assert.Less compares wall-clock duration"
	synctest.Test(t, namedBubble)
	assert.Less(t, outerElapsed, 2*time.Second)

	// Updating an outer wall-clock duration inside a bubble preserves its wall origin.
	inherited := time.Since(outerStart)
	synctest.Test(t, func(t *testing.T) {
		inherited = inherited + time.Second
	})
	assert.Less(t, inherited, 2*time.Second) // want "assert.Less compares wall-clock duration"

	// Conditional overwrite inside a bubble preserves the wall origin on the untaken path.
	condElapsed := time.Since(outerStart)
	synctest.Test(t, func(t *testing.T) {
		if ready() {
			condElapsed = time.Second
		}
	})
	assert.Less(t, condElapsed, 2*time.Second) // want "assert.Less compares wall-clock duration"

	// Cleanup registered on synctest.Test's inner testing.T runs before synctest.Test returns.
	bubbleCleanupReset := time.Since(outerStart)
	synctest.Test(t, func(t *testing.T) {
		t.Cleanup(func() {
			bubbleCleanupReset = time.Second
		})
	})
	assert.Less(t, bubbleCleanupReset, 2*time.Second)

	bubbleFn := func(t *testing.T) {
		start := time.Now()
		assert.Less(t, time.Since(start), time.Second)
	}
	synctest.Test(t, bubbleFn)

	// A by-name callback also called directly outside synctest.Test is NOT exempt.
	mixedFn := func(t *testing.T) {
		start := time.Now()
		assert.Less(t, time.Since(start), time.Second) // want "assert.Less compares wall-clock duration"
	}
	synctest.Test(t, mixedFn)
	mixedFn(t)
}

func TestScaleBubbleTimedIsAllowed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		doWork()
		t.Log(time.Since(start))
	})
}

func TestScaleBubbleEnvSkipStillFlagged(t *testing.T) { // want "TestScaleBubbleEnvSkipStillFlagged looks like an env-gated scale or performance drill"
	synctest.Test(t, func(t *testing.T) {
		if os.Getenv("RUN_SCALE") == "" {
			t.Skip("set RUN_SCALE=1")
		}
	})
}

func BenchmarkAllowed(b *testing.B) {
	start := time.Now()
	if time.Since(start) > time.Second {
		b.Fail()
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	_ = testing.AllocsPerRun(10, doWork)
	for range 5000 {
		doWork()
	}
	execSQL(`SELECT i FROM generate_series(1, 5000) i`)
}

func FuzzAllowed(f *testing.F) {
	f.Fuzz(func(t *testing.T, _ []byte) {
		start := time.Now()
		if time.Since(start) > time.Second {
			t.Fail()
		}
		for range 5000 {
			doWork()
		}
	})
}

func TestMain(m *testing.M) {
	for range 5000 {
		doWork()
	}
	os.Exit(m.Run())
}

type fakeSuite struct{}

func (fakeSuite) TestMethodIgnored(t *testing.T) {
	for range 5000 {
		doWork()
	}
}

func Testlower(t *testing.T) {
	for range 5000 {
		doWork()
	}
}

func seedHelper() {
	for range 5000 {
		doWork()
	}
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
}

func TestCallsHelperWithLargeLoop(t *testing.T) {
	reachableLargeHelper()
}

func reachableLargeHelper() {
	for range 2000 { // want "range over 2000 in a Test function"
		doWork()
	}
}

func TestCallsHelperInsideSynctestBubble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		bubbleOnlyClockHelper(t)
	})
}

func bubbleOnlyClockHelper(t *testing.T) {
	start := time.Now()
	doWork()
	assert.Less(t, time.Since(start), time.Second)
}

func BenchmarkCallsHelperAllowed(b *testing.B) {
	benchmarkOnlyHelper()
}

func benchmarkOnlyHelper() {
	for range 2000 {
		doWork()
	}
}

func TestEnvVarWithoutKeywordName(t *testing.T) {
	if os.Getenv("STORAGE_VOLUME_TEST") != "1" { // want "TestEnvVarWithoutKeywordName skips on a scale/volume environment variable"
		t.Skip("volume disabled")
	}
	doWork()
}

func TestRepoPrefixEnvAllowed(t *testing.T) {
	if os.Getenv("KENN_BENCH_POSTGRES") == "" {
		t.Skip("postgres disabled")
	}
	doWork()
}

func TestLargeTruncateFixture(t *testing.T) {
	var f *os.File
	_ = f.Truncate(40 << 20)  // want "os.File.Truncate\\(41943040\\) creates a multi-megabyte fixture"
	_ = f.Truncate(256 << 10) // small fixture is fine
}

func TestEnvVarStoredBeforeSkip(t *testing.T) {
	v, ok := os.LookupEnv("STORAGE_VOLUME_TEST")
	flag := ok && v != ""
	if !flag { // want "TestEnvVarStoredBeforeSkip skips on a scale/volume environment variable"
		t.Skip("volume disabled")
	}
	doWork()
}

func TestEnvVarOverwrittenBeforeSkipAllowed(t *testing.T) {
	v := os.Getenv("STORAGE_VOLUME_TEST")
	v = os.Getenv("INTEGRATION_ENABLED")
	if v == "" {
		t.Skip("integration disabled")
	}
	doWork()
}

func TestPollingOnlyPackageHelperAllowed(t *testing.T) {
	require.Eventually(t, pollingOnlyClockHelper, 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, pollingOnlyMemHelper, 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, pollingAndDirectClockHelper, 5*time.Second, 50*time.Millisecond)
	_ = pollingAndDirectClockHelper()
}

func pollingOnlyClockHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func pollingOnlyMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func pollingAndDirectClockHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func TestGrowthHelpersInsideSynctestBubble(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_ = growthtest.Fastest(3)
		bubbleOnlyFastestHelper()
		_ = growthtest.Allocs(3) // want "growthtest.Allocs probes process-global allocations"
	})
}

func bubbleOnlyFastestHelper() {
	_ = growthtest.Fastest(3)
}

func TestHelperSharedBetweenBubbleAndPollingAllowed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_ = bubbleAndPollingClockHelper()
		_ = bubbleAndPollingMemHelper()
	})
	require.Eventually(t, bubbleAndPollingClockHelper, 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, bubbleAndPollingMemHelper, 5*time.Second, 50*time.Millisecond)
}

func bubbleAndPollingClockHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func bubbleAndPollingMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func TestEventuallyCallbackFactoryNotExempt(t *testing.T) {
	require.Eventually(t, makePollingCondition(t), 5*time.Second, 50*time.Millisecond)
}

func makePollingCondition(t *testing.T) func() bool {
	start := time.Now()
	doWork()
	assert.Less(t, time.Since(start), time.Second) // want "assert.Less compares wall-clock duration"
	return ready
}

func TestPollingHelperThroughLocalVarAndClosure(t *testing.T) {
	cond := storedPollingOnlyHelper
	require.Eventually(t, cond, 5*time.Second, 50*time.Millisecond)

	pollClosure := func() bool {
		return closurePollingOnlyHelper()
	}
	require.Eventually(t, pollClosure, 5*time.Second, 50*time.Millisecond)

	runEventually := func(cb func() bool) {
		require.Eventually(t, cb, 5*time.Second, 50*time.Millisecond)
	}
	runEventually(forwardedPollingOnlyHelper)

	mixed := storedAndDirectHelper
	require.Eventually(t, mixed, 5*time.Second, 50*time.Millisecond)
	_ = mixed()
}

func storedPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func closurePollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func forwardedPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func storedAndDirectHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func TestVarMultiLHSLookupEnvSkip(t *testing.T) {
	var value, enabled = os.LookupEnv("RUN_STRESS")
	if !enabled || value == "" { // want "TestVarMultiLHSLookupEnvSkip skips on a scale/volume environment variable"
		t.Skip("stress disabled")
	}
	doWork()
}

func TestScaleEnvSkipViaHelper(t *testing.T) { // want "TestScaleEnvSkipViaHelper looks like an env-gated scale or performance drill"
	plainEnvSkipHelper(t)
}

func plainEnvSkipHelper(t *testing.T) {
	if os.Getenv("ENABLE_FEATURE") == "" {
		t.Skip("disabled")
	}
}

func TestFloatScalesWithDSNHelperAllowed(t *testing.T) {
	dsnSetupHelper(t)
	doWork()
}

func dsnSetupHelper(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_DSN") == "" {
		t.Skip("postgres DSN unset")
	}
}

func TestScaleTimedViaHelper(t *testing.T) { // want "TestScaleTimedViaHelper measures wall-clock duration in a scale or performance Test function"
	timedLogHelper(t)
}

func TestScaleTimedInBubbleViaHelperAllowed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		timedLogHelper(t)
	})
}

func timedLogHelper(t *testing.T) {
	start := time.Now()
	doWork()
	t.Log(time.Since(start))
}

func TestReassignedHelperVarFlowSensitive(t *testing.T) {
	fn := overwrittenPollingOnlyHelper
	require.Eventually(t, fn, 5*time.Second, 50*time.Millisecond)
	fn = plainBoolHelper
	_ = fn()

	branched := branchedPollingHelper
	if os.Getenv("USE_PLAIN") != "" {
		branched = plainBoolHelper
	}
	_ = branched()
}

func overwrittenPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func branchedPollingHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func plainBoolHelper() bool {
	return true
}

func TestClosureCaptureLoopFixedPointAndSwitchFallthrough(t *testing.T) {
	// Closure reads reassigned variable rather than stale declaration-time binding.
	fn := closureReassignedPollingOnlyHelper
	run := func() {
		_ = fn()
	}
	require.Eventually(t, fn, 5*time.Second, 50*time.Millisecond)
	fn = plainBoolHelper
	run()

	// Synchronous closure writes a captured helper variable visible to caller.
	target := plainBoolHelper
	setTarget := func() {
		target = closureCapturedTimedHelper
	}
	setTarget()
	_ = target()

	// 3-step loop propagation reaches fixed point across iterations.
	a, b, c := plainBoolHelper, plainBoolHelper, plainBoolHelper
	for range 3 {
		a = b
		b = c
		c = loopFixedPointTimedHelper
	}
	_ = a()

	// Switch fallthrough propagates bindings from the falling-through case.
	sw := plainBoolHelper
	switch {
	case os.Getenv("FALL") != "":
		sw = switchFallthroughTimedHelper
		fallthrough
	default:
		_ = sw()
	}
}

func closureReassignedPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func closureCapturedTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func loopFixedPointTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func switchFallthroughTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func TestDeferCleanupEarlyReturnEscapingAndFactoryPolling(t *testing.T) {
	// Deferred closure sees captured variable reassigned after defer registration.
	dfn := plainBoolHelper
	defer func() {
		_ = dfn()
	}()
	dfn = deferredMemHelper

	// Cleanup closure sees captured variable reassigned after t.Cleanup registration.
	cfn := plainBoolHelper
	t.Cleanup(func() {
		_ = cfn()
	})
	cfn = cleanupMemHelper

	// Deferred write to a variable never called at exit does not taint earlier calls.
	unused := plainBoolHelper
	defer func() {
		unused = deferredUnusedTimedHelper
	}()
	_ = unused()

	// Early return inside closure preserves incoming helper binding on the returned path.
	earlyTarget := earlyReturnTimedHelper
	maybeClear := func() {
		if ready() {
			return
		}
		earlyTarget = plainBoolHelper
	}
	maybeClear()
	_ = earlyTarget()

	// Escaping inner closure observes later writes to outer-closure local variable.
	var runEscaped func()
	func() {
		target := plainBoolHelper
		runEscaped = func() {
			_ = target()
		}
		target = escapingClosureTimedHelper
	}()
	runEscaped()

	// Factories returning named or wrapped helpers to require.Eventually exempt them.
	require.Eventually(t, makeNamedPollingCond(), 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, makeWrappedPollingCond(), 5*time.Second, 50*time.Millisecond)

	localFactory := func() func() bool {
		return localFactoryPollingOnlyHelper
	}
	require.Eventually(t, localFactory(), 5*time.Second, 50*time.Millisecond)

	// Calling a factory's returned helper outside polling still flags it.
	direct := makeDirectTimedCond()
	_ = direct()
}

func deferredMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func cleanupMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func deferredUnusedTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func earlyReturnTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func escapingClosureTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func makeNamedPollingCond() func() bool {
	return factoryNamedPollingOnlyHelper
}

func factoryNamedPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func makeWrappedPollingCond() func() bool {
	return func() bool {
		return factoryWrappedPollingOnlyHelper()
	}
}

func factoryWrappedPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func localFactoryPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func makeDirectTimedCond() func() bool {
	return factoryDirectTimedHelper
}

func factoryDirectTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func TestLoopBreakContinueCleanupAliasTupleSubtestAndInlineFactory(t *testing.T) {
	// Loop break and continue preserve helper selected before jumping.
	brFn := plainBoolHelper
	for range 2 {
		if ready() {
			brFn = loopBreakMemHelper
			break
		}
		brFn = plainBoolHelper
	}
	_ = brFn()

	ctFn := plainBoolHelper
	for range 2 {
		if ready() {
			ctFn = loopContinueMemHelper
			continue
		}
		ctFn = plainBoolHelper
	}
	_ = ctFn()

	// Repeated finite t.Cleanup registrations all execute in LIFO order.
	repTarget := plainBoolHelper
	step := func() {
		_ = repTarget()
		repTarget = repeatedCleanupMemHelper
	}
	t.Cleanup(step)
	t.Cleanup(step)

	// Parent t.Cleanup registered inside a subtest runs at parent exit.
	parentTarget := plainBoolHelper
	t.Run("parent-cleanup-child", func(child *testing.T) {
		_ = child
		t.Cleanup(func() {
			_ = parentTarget()
		})
	})
	parentTarget = parentCleanupMemHelper

	// Synchronous subtest replaces captured helper var; parallel subtest does not.
	syncSubFn := syncSubtestPollingOnlyHelper
	require.Eventually(t, syncSubFn, 5*time.Second, 50*time.Millisecond)
	t.Run("sync-replace", func(t *testing.T) {
		syncSubFn = plainBoolHelper
	})
	_ = syncSubFn()

	parSubFn := parallelSubtestTimedHelper
	t.Run("par-replace", func(t *testing.T) {
		t.Parallel()
		parSubFn = plainBoolHelper
	})
	_ = parSubFn()

	// Factory called through a local variable alias preserves returned helper.
	factoryAlias := makeAliasDirectMemCond
	aliased := factoryAlias()
	_ = aliased()

	// Tuple-returning factory forwarding preserves polling exemption.
	pairCond, err := wrapPollingPair()
	_ = err
	require.Eventually(t, pairCond, 5*time.Second, 50*time.Millisecond)

	// Helper returning an inline FuncLit used exclusively in require.Eventually
	// exempts the returned literal while still checking the factory body itself.
	require.Eventually(t, makeInlinePollingLitCond(), 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, makeInlineFactoryWithBadSetup(t), 5*time.Second, 50*time.Millisecond)

	directInline := makeInlineDirectLitCond()
	_ = directInline()
}

func loopBreakMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func loopContinueMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func repeatedCleanupMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func parentCleanupMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func syncSubtestPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func parallelSubtestTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func makeAliasDirectMemCond() func() bool {
	return aliasDirectMemHelper
}

func aliasDirectMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func makePollingPair() (func() bool, error) {
	return tuplePollingOnlyHelper, nil
}

func wrapPollingPair() (func() bool, error) {
	return makePollingPair()
}

func tuplePollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func makeInlinePollingLitCond() func() bool {
	start := time.Now()
	return func() bool {
		return time.Since(start) > time.Millisecond
	}
}

func makeInlineFactoryWithBadSetup(t *testing.T) func() bool {
	start := time.Now()
	assert.Less(t, time.Since(start), time.Second) // want "assert.Less compares wall-clock duration"
	return func() bool {
		return time.Since(start) > time.Millisecond
	}
}

func makeInlineDirectLitCond() func() bool {
	start := time.Now()
	return func() bool {
		return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
	}
}

func makeNamedBareMemHelper() (fn func() bool) {
	fn = namedBareMemHelper
	return
}

func namedBareMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func makeNamedDeferMemHelper() (fn func() bool) {
	defer func() {
		fn = namedDeferMemHelper
	}()
	return plainBoolHelper
}

func namedDeferMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func makeNamedBarePollingHelper() (fn func() bool) {
	fn = namedBarePollingHelper
	return
}

func namedBarePollingHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func lateParallelMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func prePauseUnreachedMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Alloc > 0
}

func helperLocalFactoryPolling(t *testing.T) {
	start := time.Now()
	makeCond := func() func() bool {
		assert.Less(t, time.Since(start), time.Second) // want "assert.Less compares wall-clock duration"
		return func() bool {
			return time.Since(start) > time.Millisecond
		}
	}
	require.Eventually(t, makeCond(), 5*time.Second, 50*time.Millisecond)
}

func TestNamedReturnsLocalFactoriesAndParallelResume(t *testing.T) {
	bare := makeNamedBareMemHelper()
	_ = bare()

	deferred := makeNamedDeferMemHelper()
	_ = deferred()

	require.Eventually(t, makeNamedBarePollingHelper(), 5*time.Second, 50*time.Millisecond)

	helperLocalFactoryPolling(t)

	// Local factory inside Test* whose returned closure is used only in require.Eventually.
	start := time.Now()
	makeCond := func() func() bool {
		assert.Less(t, time.Since(start), time.Second) // want "assert.Less compares wall-clock duration"
		return func() bool {
			return time.Since(start) > time.Millisecond
		}
	}
	require.Eventually(t, makeCond(), 5*time.Second, 50*time.Millisecond)

	// Parallel subtest resumes after parent finishes, seeing later helper reassignment.
	lateFn := plainBoolHelper
	t.Run("late-parallel-reassign", func(t *testing.T) {
		t.Parallel()
		_ = lateFn()
	})
	lateFn = lateParallelMemHelper

	// Calls before t.Parallel() stay synchronous and do not see later parent writes.
	preFn := plainBoolHelper
	t.Run("pre-parallel-sync", func(t *testing.T) {
		_ = preFn()
		t.Parallel()
	})
	preFn = prePauseUnreachedMemHelper

	// Copying a package-level SQL generator constant into a local variable still reports.
	q := copiedBigSQLConst // want "SQL generate_series generates 5000 rows"
	_ = q

	// Factory-returned callback passed to synctest.Test honors bubble context.
	makeBubbleFn := func() func(*testing.T) {
		return func(t *testing.T) {
			s := time.Now()
			doWork()
			assert.Less(t, time.Since(s), time.Second)
		}
	}
	synctest.Test(t, makeBubbleFn())

	// Generic helper passed with explicit type arguments to require.Eventually stays exempt.
	require.Eventually(t, genericPollingHelper[int], 5*time.Second, 50*time.Millisecond)
}

const copiedBigSQLConst = "SELECT * FROM generate_series(1, 5000)"

func genericPollingHelper[T any]() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func genericPollingHelper2[T, U any]() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

var opaqueInvoke = func(fn func() bool) bool {
	return fn()
}

type fnHolder struct {
	fn func() bool
}

func TestIndexingBubbleUntrackedVariadicDiscardCaptureEscapeAndParallelReplace(t *testing.T) {
	// Runtime slice indexing walks index expressions instead of treating them as generic type arguments.
	callbacks := []func() bool{plainBoolHelper}
	_ = callbacks[memIndex()]()
	require.Eventually(t, genericPollingHelper2[int, string], 5*time.Second, 50*time.Millisecond)

	// Factory-returned synctest.Test callback honors bubble context for defers and Now/Since origins,
	// while still preserving outer wall-clock origins and reporting memory probes.
	makeBubbleDefer := func() func(*testing.T) {
		return func(t *testing.T) {
			s := time.Now()
			doWork()
			defer assert.Less(t, time.Since(s), time.Second)
		}
	}
	synctest.Test(t, makeBubbleDefer())

	var bubbleDur time.Duration
	makeBubbleAssign := func() func(*testing.T) {
		return func(t *testing.T) {
			s := time.Now()
			doWork()
			bubbleDur = time.Since(s)
		}
	}
	synctest.Test(t, makeBubbleAssign())
	assert.Less(t, bubbleDur, time.Second)

	outerStart := time.Now()
	var inheritedDur time.Duration
	makeBubbleOuterStart := func() func(*testing.T) {
		return func(t *testing.T) {
			inheritedDur = time.Since(outerStart)
			var m runtime.MemStats
			runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
		}
	}
	synctest.Test(t, makeBubbleOuterStart())
	assert.Less(t, inheritedDur, time.Second) // want "assert.Less compares wall-clock duration"

	// Helpers stored in untracked non-blank destinations remain reachable.
	var holder fnHolder
	holder.fn = fieldMemHelper
	_ = holder.fn()

	var fnArr [1]func() bool
	fnArr[0] = indexMemHelper
	_ = fnArr[0]()

	var fnSlot func() bool
	fnPtr := &fnSlot
	*fnPtr = derefMemHelper
	_ = fnSlot()

	// Variadic closure arguments merge all extra callbacks into the variadic parameter.
	runVariadic := func(callbacks ...func() bool) {
		for _, cb := range callbacks {
			_ = cb()
		}
	}
	runVariadic(plainBoolHelper, variadicMemHelper)

	// Explicitly discarded factory results do not emit uncalled returned helpers,
	// while factory setup bodies and non-discarded opaque-call arguments are still checked.
	_, err := makeDiscardedMemPair()
	_ = err
	makeDiscardedMem()
	makeDiscardedMemWithBadSetup(t)
	_ = opaqueInvoke(makeOpaqueArgMem())

	// Escaping closures capture per-call factory parameter bindings independently.
	makeWrapped := func(cb func() bool) func() bool {
		return func() bool {
			return cb()
		}
	}
	firstWrapped := makeWrapped(capturedParamTimedHelper)
	secondWrapped := makeWrapped(plainBoolHelper)
	_ = firstWrapped()
	_ = secondWrapped()

	// Local closure escaping through an ordinary call inside require.Eventually stays exempt,
	// while one also passed outside polling still reports.
	escapedCond := func() bool {
		return escapedPollingOnlyHelper()
	}
	require.Eventually(t, func() bool {
		return opaqueInvoke(escapedCond)
	}, 5*time.Second, 50*time.Millisecond)

	escapedMixed := func() bool {
		return escapedMixedTimedHelper()
	}
	_ = opaqueInvoke(escapedMixed)
	require.Eventually(t, func() bool {
		return opaqueInvoke(escapedMixed)
	}, 5*time.Second, 50*time.Millisecond)

	// Named helper forwarding a callback exclusively to require.Eventually exempts it;
	// a direct-calling helper still flags it.
	waitForPollingHelper(t, namedForwardedPollingOnlyHelper)
	_ = directCallBoolHelper(namedDirectTimedHelper)

	// Parallel subtest observes parent's final replacement on resume rather than pre-pause bindings,
	// while preserving subtest-local variables set before t.Parallel().
	replacedFn := replacedBeforeParallelMemHelper
	t.Run("replaced-before-parallel", func(t *testing.T) {
		t.Parallel()
		_ = replacedFn()
	})
	replacedFn = plainBoolHelper

	replacedPollFn := replacedBeforeParallelPollingHelper
	require.Eventually(t, replacedPollFn, 5*time.Second, 50*time.Millisecond)
	t.Run("replaced-before-parallel-polling", func(t *testing.T) {
		t.Parallel()
		_ = replacedPollFn()
	})
	replacedPollFn = plainBoolHelper

	t.Run("subtest-local-preserved", func(t *testing.T) {
		localDur := time.Since(outerStart)
		t.Parallel()
		assert.Less(t, localDur, time.Second) // want "assert.Less compares wall-clock duration"
	})
}

func memIndex() int {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return 0
}

func fieldMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func indexMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func derefMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func variadicMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func makeDiscardedMemPair() (func() bool, error) {
	return discardedPairMemHelper, nil
}

func discardedPairMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Alloc > 0
}

func makeDiscardedMem() func() bool {
	return discardedStandaloneMemHelper
}

func discardedStandaloneMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Alloc > 0
}

func makeDiscardedMemWithBadSetup(t *testing.T) func() bool {
	start := time.Now()
	assert.Less(t, time.Since(start), time.Second) // want "assert.Less compares wall-clock duration"
	return discardedSetupMemHelper
}

func discardedSetupMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Alloc > 0
}

func makeOpaqueArgMem() func() bool {
	return opaqueArgMemHelper
}

func opaqueArgMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return m.Alloc > 0
}

func capturedParamTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func escapedPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func escapedMixedTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func waitForPollingHelper(t *testing.T, fn func() bool) {
	if fn == nil {
		return
	}
	require.Eventually(t, fn, 5*time.Second, 50*time.Millisecond)
}

func namedForwardedPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func directCallBoolHelper(fn func() bool) bool {
	return fn()
}

func namedDirectTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func replacedBeforeParallelMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Alloc > 0
}

func replacedBeforeParallelPollingHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func makeDiscardedInlineMemPair() (func(), error) {
	var setup runtime.MemStats
	runtime.ReadMemStats(&setup) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return func() {
		var discarded runtime.MemStats
		runtime.ReadMemStats(&discarded)
	}, nil
}

func passthroughCond(fn func() bool) func() bool {
	return fn
}

func passthroughPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func passthroughDirectTimedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

type methodCtorHolder struct{}

func newMemMethodHolder() methodCtorHolder {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return methodCtorHolder{}
}

func (methodCtorHolder) cleanHelperMethod() {}

func TestDiscardedInlinePassthroughAndMethodCtor(t *testing.T) {
	// Discarded inline callback from a named factory does not warn; setup still warns.
	_, err := makeDiscardedInlineMemPair()
	_ = err

	// Discarded inline callback from a local factory does not warn; setup still warns.
	makeLocalInline := func() func() {
		var setup runtime.MemStats
		runtime.ReadMemStats(&setup) // want "runtime.ReadMemStats probes process-global allocations or memory"
		return func() {
			var discarded runtime.MemStats
			runtime.ReadMemStats(&discarded)
		}
	}
	_ = makeLocalInline()
	makeLocalInline()

	// Callback returned unchanged through a helper preserves polling exemption and direct reporting.
	start := time.Now()
	require.Eventually(t, passthroughCond(passthroughPollingOnlyHelper), 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, passthroughCond(func() bool {
		return time.Since(start) > time.Millisecond
	}), 5*time.Second, 50*time.Millisecond)
	direct := passthroughCond(passthroughDirectTimedHelper)
	_ = direct()

	// Constructor expression before a helper method is still walked.
	newMemMethodHolder().cleanHelperMethod()

	// Deferring or launching a polling-forwarding helper preserves polling exemption.
	defer waitForPollingHelper(t, deferredPollingOnlyHelper)
	go waitForPollingHelper(t, goPollingOnlyHelper)

	// Calling a polling-forwarding helper through a local alias preserves inline polling exemption.
	aliasWait := waitForPollingHelper
	aliasWait(t, func() bool {
		return time.Since(start) > time.Millisecond
	})

	// Discarded passthrough callback does not make a named memory helper reachable.
	passthroughCond(func() bool {
		return discardedPassthroughMemHelper()
	})

	// Clean method on a factory-returned function value does not execute the unused callback;
	// a method that invokes its receiver still reports.
	makeUnusedCallback().clean()
	makeInvokedCallback().invoke()
}

func deferredPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func goPollingOnlyHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func discardedPassthroughMemHelper() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.Alloc > 0
}

type testCallback func()

func (testCallback) clean() {}

func (c testCallback) invoke() { c() }

func makeUnusedCallback() testCallback {
	return func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
	}
}

func makeInvokedCallback() testCallback {
	return func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	}
}

func (c testCallback) identity() testCallback { return c }

type boolCallback func() bool

func (c boolCallback) run() bool { return c() }

type methodExprForwarder struct{}

func (methodExprForwarder) waitFor(t *testing.T, fn func() bool) {
	require.Eventually(t, fn, 5*time.Second, 50*time.Millisecond)
}

func (methodExprForwarder) passthrough(fn func() bool) func() bool {
	return fn
}

func methodExprPollingHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func methodExprDeferredPollingHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func methodExprReturnedPollingHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func maybeCallHelper(run bool, fn func()) {
	if run {
		fn()
	}
}

func newEscapedMemMethodHolder() methodCtorHolder {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return methodCtorHolder{}
}

func makeDiscardedMethodCallback() testCallback {
	return func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
	}
}

func makeIdentityCallback() testCallback {
	return func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	}
}

func TestBoundMethodMethodExprAndDeferredConditional(t *testing.T) {
	// Discarding a bound method value does not execute the receiver callback.
	_ = makeDiscardedMethodCallback().invoke

	// Using a bound method value exclusively in require.Eventually keeps polling exemption.
	start := time.Now()
	makePollingBool := func() boolCallback {
		return func() bool {
			return time.Since(start) > time.Millisecond
		}
	}
	require.Eventually(t, makePollingBool().run, 5*time.Second, 50*time.Millisecond)

	// Deferring a bound method value does not mutate pre-return state.
	deferredElapsed := time.Second
	var setElapsedCb testCallback = func() {
		deferredElapsed = time.Since(start)
	}
	defer setElapsedCb.invoke()
	assert.Less(t, deferredElapsed, 2*time.Second)

	// Method returning its function-typed receiver preserves diagnostics when called.
	makeIdentityCallback().identity()()

	// Method expressions shift explicit receiver argument when forwarding callbacks.
	var mf methodExprForwarder
	(methodExprForwarder).waitFor(mf, t, methodExprPollingHelper)
	defer (methodExprForwarder).waitFor(mf, t, methodExprDeferredPollingHelper)
	require.Eventually(t, (methodExprForwarder).passthrough(mf, methodExprReturnedPollingHelper), 5*time.Second, 50*time.Millisecond)

	// Conditional deferred helper does not unconditionally clear measured duration.
	condElapsed := time.Since(start)
	defer func() {
		assert.Less(t, condElapsed, time.Second) // want "assert.Less compares wall-clock duration"
	}()
	defer maybeCallHelper(false, func() {
		condElapsed = time.Second
	})

	// Passing a constructed object's helper method value still walks the constructor.
	t.Log(newEscapedMemMethodHolder().cleanHelperMethod)

	// Repeated method binding in a loop terminates and keeps reachable diagnostics.
	var loopCb testCallback = func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	}
	for range 2 {
		loopCb = loopCb.invoke
	}
	loopCb()

	// Recursive t.Cleanup registration of a bound method terminates.
	var recCb testCallback
	recGuard := false
	recCb = func() {
		if !recGuard {
			recGuard = true
			t.Cleanup(recCb.invoke)
		}
	}
	t.Cleanup(recCb.invoke)

	// Factory returning a polling-forwarding helper preserves polling exemption.
	makePollingWaiter()(t, factoryReturnedWaiterPollingHelper)

	// Returning a bound method preserves receiver dependencies when called and stays quiet when discarded.
	makeBoundInvoked()()
	_ = makeBoundDiscarded()

	// Merging clean and invoke bound methods keeps each receiver paired with its own method.
	var harmlessCb testCallback = func() {}
	mergedMethod := makeUnusedMergedCallback().clean
	if ready() {
		mergedMethod = harmlessCb.invoke
	}
	mergedMethod()

	// Substituted receiver literal returned inside a polling wrapper keeps polling context.
	makeWaiterBool := func() boolCallback {
		return func() bool {
			return time.Since(start) > time.Millisecond
		}
	}
	makeWaiterBool().waiter(t)()

	// Two-iteration loop wrapping a bound method in a returned closure terminates
	// and preserves diagnostics.
	var wrapLoopCb testCallback = func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	}
	wrapBound := func(fn func()) testCallback {
		return func() { fn() }
	}
	for range 2 {
		wrapLoopCb = wrapBound(wrapLoopCb.invoke)
	}
	wrapLoopCb()

	// Ranging over variadic polling callbacks preserves polling exemption while
	// direct execution in a range loop still flags timing comparisons.
	waitAllPollingHelper(t,
		func() bool { return time.Since(start) > time.Millisecond },
		rangePollingNamedHelper,
	)
	runAllDirectHelper(func() bool {
		return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
	})

	// Local factory returning a bound method preserves captured wall-clock origins
	// when invoked and stays quiet when discarded.
	makeBoundTimingChecker := func() func() {
		elapsed := time.Since(start)
		var cb testCallback = func() {
			assert.Less(t, elapsed, time.Second) // want "assert.Less compares wall-clock duration"
		}
		return cb.invoke
	}
	makeBoundTimingChecker()()
	makeDiscardedBoundTimingChecker := func() func() {
		elapsed := time.Since(start)
		var cb testCallback = func() {
			assert.Less(t, elapsed, time.Second)
		}
		return cb.invoke
	}
	_ = makeDiscardedBoundTimingChecker()

	// Chaining cb.inBubble then cb.invoke preserves the bubble exemption.
	var bubbleCb tCallback = bubbleChainedTimingHelper
	bubbleCb = bubbleCb.inBubble
	bubbleCb = bubbleCb.invoke
	bubbleCb(t)

	// Calling a factory-returned bound method does not treat the discarded
	// receiver's return value as the method's own return callable.
	makeDiscardRecvFactory()()()

	// Function-type conversion passed exclusively to require.Eventually preserves polling context.
	convertedPoll := func() bool {
		return time.Since(start) > time.Millisecond
	}
	require.Eventually(t, boolCallback(convertedPoll), 5*time.Second, 50*time.Millisecond)
	require.Eventually(t, boolCallback(convertedPollingNamedHelper), 5*time.Second, 50*time.Millisecond)

	// Local variadic helper ranging over inline callbacks for require.Eventually preserves polling context.
	localWaitAll := func(fns ...func() bool) {
		for _, fn := range fns {
			require.Eventually(t, fn, 5*time.Second, 50*time.Millisecond)
		}
	}
	localWaitAll(
		func() bool { return time.Since(start) > time.Millisecond },
		func() bool { return time.Since(start) < time.Second },
	)

	// Factory returning a method expression preserves explicit receiver argument offset.
	getMethodExprWaiter()(methodExprWaiterRecv{}, t, func() bool {
		return time.Since(start) > time.Millisecond
	})

	// Go 1.23 range-over-func invokes the iterator directly.
	for range probeIteratorHelper {
	}

	// Wrapping a bound method and passing it only to require.Eventually preserves bound receiver polling context.
	var wrappedBoolCb boolCallback = func() bool {
		return time.Since(start) > time.Millisecond
	}
	require.Eventually(t, wrapBoolHelper(wrappedBoolCb.run), 5*time.Second, 50*time.Millisecond)

	// Binding a closure receiver whose return is discarded does not execute that discarded return.
	bindDiscardRecvFactory(func() func() {
		return func() {
			var m runtime.MemStats
			runtime.ReadMemStats(&m)
		}
	})()()

	// Nested factory returning a closure that calls another factory still reaches the inner probe.
	forwardNestedFactory()()()

	// Mutually-returning closures terminate during summary and preserve reachability.
	makeMutualStep()()()

	// Inline and stored function-slice literals preserve polling exemptions across
	// expansion, slice parameters, iteration, defer, and go calls, while still
	// checking expressions evaluated during slice construction.
	waitAllPollingHelper(t, []func() bool{
		sliceLitPollingHelper,
		func() bool { return time.Since(start) > time.Millisecond },
	}...)
	storedPollFns := []func() bool{
		sliceLitStoredPollingHelper,
		func() bool { return time.Since(start) < time.Second },
	}
	waitAllSlicePollingHelper(t, storedPollFns)
	defer waitAllPollingHelper(t, storedPollFns...)
	go waitAllPollingHelper(t, []func() bool{
		func() bool { return time.Since(start) > time.Millisecond },
	}...)
	for _, fn := range storedPollFns {
		require.Eventually(t, fn, 5*time.Second, 50*time.Millisecond)
	}
	waitAllPollingHelper(t, []func() bool{
		sliceConstructProbeHelper(),
	}...)

	// Curried factory carries captured parameter and receiver bindings through
	// nested returned closures, reporting invoked probes and keeping discarded ones quiet.
	nestCurriedFactory(curriedInvokedProbe)()()
	_ = nestCurriedFactory(curriedDiscardedProbe)()
	testCallback(curriedRecvInvokedProbe).nestRecvFactory()()()

	// Returning a function slice from a helper preserves polling exemptions when
	// expanded into a polling waiter, while still checking factory setup and direct calls.
	waitAllPollingHelper(t, makeReturnedPollSlice()...)
	waitAllPollingHelper(t, makeReturnedPollSliceWithSetupProbe()...)
	runAllDirectHelper(makeReturnedDirectSlice()...)

	// Calling a factory-returned anonymous function preserves polling exemptions
	// and parameter forwarding while still flagging direct execution.
	makeAnonPollingWaiter()(t, func() bool {
		return time.Since(start) > time.Millisecond
	})
	makeAnonPollingWaiter()(t, anonPollingNamedHelper)
	forwardAnonPollingWaiter()(t, func() bool {
		return time.Since(start) > time.Millisecond
	})
	require.Eventually(t, makeAnonIdentityWaiter()(func() bool {
		return time.Since(start) > time.Millisecond
	}), 5*time.Second, 50*time.Millisecond)
	makeAnonDirectCaller()(func() bool {
		return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
	})
	makeAnonCurry()(anonCurriedProbe)()
	_ = makeAnonCurry()(anonCurriedDiscardedProbe)

	// Currying a bound method whose receiver return is discarded keeps that discarded
	// return value quiet.
	holdCurriedMethod(funcFactoryCallback(curriedDiscardedRecvProbe).callAndReturnHarmless)()()()

	// Forwarding a curried factory through a helper with reordered parameters preserves
	// captured argument bindings and keeps discarded results quiet.
	forwardReorderedCurried(curriedHarmless, curriedForwardedProbe)()()
	_ = forwardReorderedCurried(curriedHarmless, curriedForwardedDiscardedProbe)()
	forwardConcreteCurried()()()
}

func makePollingWaiter() func(*testing.T, func() bool) {
	return waitForPollingHelper
}

func factoryReturnedWaiterPollingHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func makeBoundInvoked() func() {
	return makeBoundInvokedTarget().invoke
}

func makeBoundInvokedTarget() testCallback {
	return func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	}
}

func makeBoundDiscarded() func() {
	return makeBoundDiscardedTarget().invoke
}

func makeBoundDiscardedTarget() testCallback {
	return func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
	}
}

func makeUnusedMergedCallback() testCallback {
	return func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
	}
}

func (c boolCallback) waiter(t *testing.T) func() {
	return func() {
		require.Eventually(t, c, 5*time.Second, 50*time.Millisecond)
	}
}

func waitAllPollingHelper(t *testing.T, fns ...func() bool) {
	t.Helper()
	for _, fn := range fns {
		require.Eventually(t, fn, 5*time.Second, 50*time.Millisecond)
	}
}

func rangePollingNamedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func runAllDirectHelper(fns ...func() bool) {
	for _, fn := range fns {
		_ = fn()
	}
}

type tCallback func(*testing.T)

func (c tCallback) inBubble(t *testing.T) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		c(t)
	})
}

func (c tCallback) invoke(t *testing.T) {
	t.Helper()
	c(t)
}

func bubbleChainedTimingHelper(t *testing.T) {
	t.Helper()
	start := time.Now()
	doWork()
	assert.Less(t, time.Since(start), time.Second)
}

type funcFactoryCallback func() func()

func (c funcFactoryCallback) callAndReturnHarmless() func() {
	_ = c()
	return func() {}
}

func discardedRecvReturnsMemProbe() func() {
	return func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
	}
}

func makeDiscardRecvFactory() func() func() {
	return funcFactoryCallback(discardedRecvReturnsMemProbe).callAndReturnHarmless
}

func convertedPollingNamedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

type methodExprWaiterRecv struct{}

func (methodExprWaiterRecv) wait(t *testing.T, fn func() bool) {
	t.Helper()
	require.Eventually(t, fn, 5*time.Second, 50*time.Millisecond)
}

func getMethodExprWaiter() func(methodExprWaiterRecv, *testing.T, func() bool) {
	return methodExprWaiterRecv.wait
}

func probeIteratorHelper(yield func() bool) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	yield()
}

func wrapBoolHelper(fn func() bool) func() bool {
	return func() bool { return fn() }
}

func bindDiscardRecvFactory(c funcFactoryCallback) func() func() {
	return c.callAndReturnHarmless
}

func makeNestedProbe() func() {
	return func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	}
}

func forwardNestedFactory() func() func() {
	return func() func() {
		return makeNestedProbe()
	}
}

type recursiveStep func() recursiveStep

func unusedSelfReturningStep() recursiveStep {
	var next recursiveStep
	next = func() recursiveStep { return next }
	return next
}

func makeMutualStep() recursiveStep {
	var a, b recursiveStep
	a = func() recursiveStep { return b }
	b = func() recursiveStep {
		var m runtime.MemStats
		runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
		return a
	}
	return a
}

func sliceLitPollingHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func sliceLitStoredPollingHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func waitAllSlicePollingHelper(t *testing.T, fns []func() bool) {
	t.Helper()
	for _, fn := range fns {
		require.Eventually(t, fn, 5*time.Second, 50*time.Millisecond)
	}
}

func sliceConstructProbeHelper() func() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return func() bool { return true }
}

func nestCurriedFactory(fn func()) func() func() {
	return func() func() {
		return fn
	}
}

func curriedInvokedProbe() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
}

func curriedDiscardedProbe() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
}

func (c testCallback) nestRecvFactory() func() func() {
	return func() func() {
		return c
	}
}

func curriedRecvInvokedProbe() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
}

func returnedPollSliceNamedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func makeReturnedPollSlice() []func() bool {
	return []func() bool{
		returnedPollSliceNamedHelper,
		func() bool {
			start := time.Now()
			doWork()
			return time.Since(start) > time.Millisecond
		},
	}
}

func makeReturnedPollSliceWithSetupProbe() []func() bool {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
	return []func() bool{func() bool { return true }}
}

func returnedDirectSliceNamedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond // want "wall-clock duration comparison in Test function"
}

func makeReturnedDirectSlice() []func() bool {
	return []func() bool{returnedDirectSliceNamedHelper}
}

func makeAnonPollingWaiter() func(*testing.T, func() bool) {
	return func(t *testing.T, fn func() bool) {
		require.Eventually(t, fn, 5*time.Second, 50*time.Millisecond)
	}
}

func forwardAnonPollingWaiter() func(*testing.T, func() bool) {
	return makeAnonPollingWaiter()
}

func anonPollingNamedHelper() bool {
	start := time.Now()
	doWork()
	return time.Since(start) > time.Millisecond
}

func makeAnonIdentityWaiter() func(func() bool) func() bool {
	return func(fn func() bool) func() bool {
		return fn
	}
}

func makeAnonDirectCaller() func(func() bool) {
	return func(fn func() bool) {
		fn()
	}
}

func makeAnonCurry() func(func()) func() {
	return func(fn func()) func() {
		return func() {
			fn()
		}
	}
}

func anonCurriedProbe() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
}

func anonCurriedDiscardedProbe() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
}

func holdCurriedMethod(fn func() func()) func() func() func() {
	return func() func() func() {
		return fn
	}
}

func curriedDiscardedRecvProbe() func() {
	return func() {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
	}
}

func curriedHarmless() {}

func forwardReorderedCurried(unused, fn func()) func() func() {
	return nestCurriedFactory(fn)
}

func curriedForwardedProbe() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
}

func curriedForwardedDiscardedProbe() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
}

func forwardConcreteCurried() func() func() {
	return nestCurriedFactory(curriedConcreteProbe)
}

func curriedConcreteProbe() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
}

var (
	pkgCachedCallback func()
	pkgCachedElapsed  time.Duration
	pkgCheckedDur     time.Duration
)

func runPkgCachedCallback() {
	if pkgCachedCallback != nil {
		pkgCachedCallback()
	}
}

func pkgCachedCallbackProbe() {
	var m runtime.MemStats
	runtime.ReadMemStats(&m) // want "runtime.ReadMemStats probes process-global allocations or memory"
}

func TestPkgCachedCallback(t *testing.T) {
	runPkgCachedCallback()
	pkgCachedCallback = pkgCachedCallbackProbe
	runPkgCachedCallback()
}

func recordPkgCachedElapsed() {
	start := time.Now()
	pkgCachedElapsed = time.Since(start)
}

func TestPkgCachedElapsedFirst(t *testing.T) {
	recordPkgCachedElapsed()
}

func TestPkgCachedElapsedSecond(t *testing.T) {
	recordPkgCachedElapsed()
	if pkgCachedElapsed > time.Second { // want "wall-clock duration comparison in Test function"
		t.Fatal("too slow")
	}
}

func checkPkgCheckedDur(t *testing.T) {
	if pkgCheckedDur > time.Second { // want "wall-clock duration comparison in Test function"
		t.Fatal("too slow")
	}
}

func TestPkgCheckedDur(t *testing.T) {
	checkPkgCheckedDur(t)
	start := time.Now()
	pkgCheckedDur = time.Since(start)
	checkPkgCheckedDur(t)
}

// --- Tests without anything to report are skipped, the others are not ---

const splitSeedSQL = "SELECT i FROM generate_" + "series(1, 5000) i"

func TestSplitSQLConstant(t *testing.T) {
	execSQL(splitSeedSQL)                                    // want "SQL generate_series generates 5000 rows in a Test function"
	execSQL("SELECT i FROM Generate_" + "Series(1, 6000) i") // want "SQL generate_series generates 6000 rows in a Test function"
}

type probeFixture struct{}

func (probeFixture) outer()    { probeFixture{}.inner(2000) }
func (probeFixture) inner(int) { probeFixture.expression(probeFixture{}) }
func (probeFixture) expression() {
	for i := 0; i < 3000; i++ { // want "loop runs 3000 iterations in a Test function"
		doWork()
	}
}

func TestTriggerBehindMethods(t *testing.T) {
	probeFixture{}.outer()
}

func waitForever() {
	for {
		doWork()
	}
}

// The code after a helper that never returns is not reached, whether or not
// an earlier test already walked the helper.
func TestNeverReturnsFirst(t *testing.T) {
	waitForever()
}

func TestNeverReturnsSecond(t *testing.T) {
	start := time.Now()
	waitForever()
	if elapsed := time.Since(start); elapsed > time.Second { // want "wall-clock duration comparison in Test function"
		t.Fatal("too slow")
	}
}

// --- Nested loops ---

// Walking each loop twice per level would take 2^24 walks of the innermost body.
func TestDeeplyNestedLoops(t *testing.T) {
	n := len(t.Name())
	start := time.Now()
	for range n {
		for range n {
			for range n {
				for range n {
					for range n {
						for range n {
							for range n {
								for range n {
									for range n {
										for range n {
											for range n {
												for range n {
													for range n {
														for range n {
															for range n {
																for range n {
																	for range n {
																		for range n {
																			for range n {
																				for range n {
																					for range n {
																						for range n {
																							for range n {
																								for range n {
																									if time.Since(start) > time.Second { // want "wall-clock duration comparison in Test function"
																										t.Fatal("too slow")
																									}
																								}
																							}
																						}
																					}
																				}
																			}
																		}
																	}
																}
															}
														}
													}
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}
}

// The inner loop needs several iterations, in every iteration of the outer
// one, before the elapsed time reaches the comparison.
func TestNestedLoopsCarryOrigins(t *testing.T) {
	n := len(t.Name())
	var a, b, c time.Duration
	for range n {
		for range n {
			if c > time.Second { // want "wall-clock duration comparison in Test function"
				t.Fatal("too slow")
			}
			c = b
			b = a
			a = time.Since(time.Now())
		}
	}
}

// The defer runs when the callback returns, after the loops around it.
func TestNestedLoopsWithDefer(t *testing.T) {
	n := len(t.Name())
	var elapsed time.Duration
	run := func() {
		for range n {
			for range n {
				defer func() { elapsed = time.Since(time.Now()) }()
			}
		}
	}
	for range n {
		run()
	}
	if elapsed > time.Second { // want "wall-clock duration comparison in Test function"
		t.Fatal("too slow")
	}
}
