package a

import (
	"os"
	"path"
	"path/filepath"
	"sync"

	"github.com/stretchr/testify/require"
	"testing"
)

type database struct{}

func (*database) Close() error               { return nil }
func (*database) Ping() error                { return nil }
func startWorker(t *testing.T, db *database) { t.Cleanup(func() { _ = db }) }
func startWithError(t *testing.T, db *database) error {
	t.Cleanup(func() { _ = db })
	return nil
}

func TestAssignedHelperCall(t *testing.T) {
	db := &database{}
	err := startWithError(t, db)
	_ = err
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
}

func startPath(t *testing.T, dir string) { t.Cleanup(func() { _ = dir }) }

func TestPathPassedThroughJoin(t *testing.T) {
	dir := t.TempDir()
	name := "file"
	startPath(t, filepath.Join(dir, name))
	defer os.RemoveAll(name)
	defer os.RemoveAll(dir) // want "register resource release with t.Cleanup before calling the helper"
	other := t.TempDir()
	startPath(t, path.Join(other, name))
	defer os.RemoveAll(other) // want "register resource release with t.Cleanup before calling the helper"
}

func consumeLength(int)  {}
func consumePath(string) {}

func startLengthDirect(t *testing.T, dir string) {
	go consumeLength(len(dir))
	t.Cleanup(func() {})
}

func startLengthAssigned(t *testing.T, dir string) {
	n := len(dir)
	go consumeLength(n)
	t.Cleanup(func() {})
}

func startLengthAndPath(t *testing.T, dir string) {
	go func() { consumeLength(len(dir)); consumePath(dir) }()
	t.Cleanup(func() {})
}

func startComplexLength(t *testing.T, dir string) {
	go consumeLength(len(filepath.Join(dir, "x")))
	t.Cleanup(func() {})
}

func startShadowedLength(t *testing.T, dir string) {
	len := func(s string) int { consumePath(s); return 0 }
	go consumeLength(len(dir))
	t.Cleanup(func() {})
}

func TestBackgroundStringLength(t *testing.T) {
	direct := t.TempDir()
	startLengthDirect(t, direct)
	defer os.RemoveAll(direct)
	assigned := t.TempDir()
	startLengthAssigned(t, assigned)
	defer os.RemoveAll(assigned)
	both := t.TempDir()
	startLengthAndPath(t, both)
	defer os.RemoveAll(both) // want "register resource release with t.Cleanup before calling the helper"
	complex := t.TempDir()
	startComplexLength(t, complex)
	defer os.RemoveAll(complex) // want "register resource release with t.Cleanup before calling the helper"
	shadowed := t.TempDir()
	startShadowedLength(t, shadowed)
	defer os.RemoveAll(shadowed) // want "register resource release with t.Cleanup before calling the helper"
}

type simpleDB struct{}

func (*simpleDB) Close()                     {}
func startSimple(t *testing.T, db *simpleDB) { t.Cleanup(func() { _ = db }) }
func TestMethodValue(t *testing.T) {
	db := &simpleDB{}
	startSimple(t, db)
	t.Cleanup(db.Close) // want "register resource cleanup"
}
func TestWrappedCleanup(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	t.Cleanup(func() { require.NoError(t, db.Close(), "close database") }) // want "register resource cleanup"
}
func startTB(t testing.TB, db *database) { t.Cleanup(func() { _ = db }) }
func testTB(t testing.TB) {
	db := &database{}
	startTB(t, db)
	t.Cleanup(func() { _ = db.Close() }) // want "register resource cleanup"
}

func logOnly(t *testing.T, db *database) {
	t.Log(db)
	t.Cleanup(func() {})
}

func TestSynchronousResourceUse(t *testing.T) {
	db := &database{}
	logOnly(t, db)
	defer db.Close()
}

func logDuringCleanup(t *testing.T, db *database) {
	t.Cleanup(func() { t.Log(db); t.Logf("%p %s", db, t.Name()) })
}

func TestCleanupArgumentIsNotBackgroundUse(t *testing.T) {
	db := &database{}
	logDuringCleanup(t, db)
	defer db.Close()
}

func logPingDuringCleanup(t *testing.T, db *database) {
	t.Cleanup(func() { t.Log(db.Ping()) })
}

func TestCleanupLoggedMethodUsesResource(t *testing.T) {
	db := &database{}
	logPingDuringCleanup(t, db)
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
}

func startBackground(t *testing.T, db *database) {
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _ = db }()
	t.Cleanup(wg.Wait)
}

func TestBackgroundResourceUse(t *testing.T) {
	db := &database{}
	startBackground(t, db)
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
}

type cleanupService struct{ db *database }

func newCleanupService(db *database) *cleanupService { return &cleanupService{db: db} }
func (*cleanupService) Stop()                        {}
func startAliasedService(t *testing.T, db *database) *cleanupService {
	service := newCleanupService(db)
	alias := service
	t.Cleanup(alias.Stop)
	return service
}

func TestCleanupThroughLocals(t *testing.T) {
	db := &database{}
	service := startAliasedService(t, db)
	_ = service
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
}

func startSelected(t *testing.T, active, inactive *database) {
	a, b := active, inactive
	_ = b
	t.Cleanup(func() { _ = a })
}

func TestIndependentResources(t *testing.T) {
	active, inactive := &database{}, &database{}
	startSelected(t, active, inactive)
	t.Cleanup(func() { _ = inactive.Close() })
	t.Cleanup(func() { _ = active.Close() }) // want "register resource cleanup"
}

func newService(db *database) (*cleanupService, error) { return newCleanupService(db), nil }

func startFromConstructor(t *testing.T, db *database) {
	service, err := newService(db)
	_ = err
	t.Cleanup(service.Stop)
}

func TestMultiResultConstructorLinksArgument(t *testing.T) {
	db := &database{}
	startFromConstructor(t, db)
	t.Cleanup(func() { _ = db.Close() }) // want "register resource cleanup"
}

// unusedClosure pins the analyzer limit for uncalled closures.
func unusedClosure(t *testing.T, db *database) {
	f := func() { go func() { _ = db }() }
	_ = f
	var captured *database
	g := func() { captured = db }
	_ = g
	t.Cleanup(func() { _ = captured })
}
func TestUnusedClosure(t *testing.T) {
	db := &database{}
	unusedClosure(t, db)
	defer db.Close()
}

// Multiple test parameters are ambiguous, so the analyzer skips this function.
func multipleTests(parent, child *testing.T) {
	db := &database{}
	startWorker(child, db)
	parent.Cleanup(func() { db.Close() })
}

func TestSubtest(t *testing.T) {
	t.Run("child", func(child *testing.T) {
		active := &database{}
		startWorker(child, active)
		defer active.Close() // want "register resource release with t.Cleanup before calling the helper"
	})
}

type harness struct{}

func (*harness) start(t *testing.T, db *database) { t.Cleanup(func() { _ = db }) }

func TestBoundMethodValue(t *testing.T) {
	var h harness
	db := &database{}
	start := h.start
	start(t, db)
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
}

func (*cleanupService) Shutdown() error { return nil }

func TestOrder(t *testing.T) {
	db := &database{}
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
	startWorker(t, db)
	db2 := &database{}
	(startWorker(t, db2))
	defer db2.Close() // want "register resource release with t.Cleanup before calling the helper"
	db3 := &database{}
	t.Cleanup(func() { db3.Close() })
	startWorker(t, db3)
	db5 := &database{}
	startWorker(t, db5)
	defer func() { db5.Close() }() // want "register resource release with t.Cleanup before calling the helper"
	db6 := &database{}
	startWorker(t, db6)
	defer (db6.Close)() // want "register resource release with t.Cleanup before calling the helper"
	db7 := &database{}
	startWorker(t, db7)
	defer (func() { db7.Close() })() // want "register resource release with t.Cleanup before calling the helper"
	db8, other8 := &database{}, &database{}
	startWorker(t, db8)
	other8.Close()
	defer db8.Close() // want "register resource release with t.Cleanup before calling the helper"
}

func startService(t *testing.T, db *database) *cleanupService {
	t.Cleanup(func() { _ = db })
	return &cleanupService{}
}

func TestScheduledStops(t *testing.T) {
	t.Run("cleanup after cleanup release", func(t *testing.T) {
		db := &database{}
		svc := startService(t, db)
		t.Cleanup(func() { db.Close() })
		t.Cleanup(svc.Stop)
	})
	t.Run("cleanup closure after cleanup release", func(t *testing.T) {
		db := &database{}
		svc := startService(t, db)
		t.Cleanup(func() { db.Close() })
		t.Cleanup(func() { svc.Stop() })
	})
	t.Run("defer after deferred release", func(t *testing.T) {
		db := &database{}
		svc := startService(t, db)
		defer db.Close()
		defer svc.Stop()
	})
	t.Run("defer closure after deferred release", func(t *testing.T) {
		db := &database{}
		svc := startService(t, db)
		defer db.Close()
		defer func() { svc.Stop() }()
	})
	t.Run("defer before cleanup release", func(t *testing.T) {
		db := &database{}
		svc := startService(t, db)
		defer svc.Stop()
		t.Cleanup(func() { db.Close() })
	})
	t.Run("cleanup before cleanup release", func(t *testing.T) {
		db := &database{}
		svc := startService(t, db)
		t.Cleanup(svc.Stop)
		t.Cleanup(func() { db.Close() }) // want "register resource cleanup"
	})
	t.Run("defer before deferred release", func(t *testing.T) {
		db := &database{}
		svc := startService(t, db)
		defer svc.Stop()
		defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
	})
	t.Run("cleanup after deferred release", func(t *testing.T) {
		db := &database{}
		svc := startService(t, db)
		defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
		t.Cleanup(svc.Stop)
	})
	t.Run("defer before direct release", func(t *testing.T) {
		db := &database{}
		svc := startService(t, db)
		defer svc.Stop()
		db.Close() // want "register resource cleanup"
	})
	t.Run("cleanup before direct release", func(t *testing.T) {
		db := &database{}
		svc := startService(t, db)
		t.Cleanup(svc.Stop)
		db.Close() // want "register resource cleanup"
	})
}

func TestStoppedAfterDeferredRelease(t *testing.T) {
	db2 := &database{}
	svc2 := startService(t, db2)
	defer func() { db2.Close() }()
	svc2.Stop()
}

func TestStopInReleaseClosure(t *testing.T) {
	db1 := &database{}
	svc1 := startService(t, db1)
	defer func() { svc1.Stop(); db1.Close() }()
	db2 := &database{}
	svc2 := startService(t, db2)
	defer func() { db2.Close(); svc2.Stop() }() // want "register resource release with t.Cleanup before calling the helper"
	db3 := &database{}
	svc3 := startService(t, db3)
	t.Cleanup(func() { require.NoError(t, svc3.Shutdown()); db3.Close() })
}

func TestCleanupRelease(t *testing.T) {
	db2 := &database{}
	startWorker(t, db2)
	t.Cleanup(func() {
		if db2 != nil {
			db2.Close()
		}
	})
	db3 := &database{}
	startWorker(t, db3)
	t.Cleanup(func() { // want "register resource cleanup"
		if err := db3.Close(); err != nil {
			t.Log(err)
		}
	})
}

func TestDirectReleases(t *testing.T) {
	db1 := &database{}
	startWorker(t, db1)
	if err := db1.Close(); err != nil { // want "register resource cleanup"
		t.Log(err)
	}
	db2 := &database{}
	db2.Close()
	startWorker(t, db2)
	db3 := &database{}
	svc3 := startService(t, db3)
	svc3.Stop()
	db3.Close()
	db4 := &database{}
	svc4 := startService(t, db4)
	db4.Close() // want "register resource cleanup"
	svc4.Stop()
	db5 := &database{}
	svc5 := startService(t, db5)
	closeErr, stopErr := db5.Close(), svc5.Shutdown() // want "register resource cleanup"
	_, _ = closeErr, stopErr
}

func TestConditionalStopBeforeRelease(t *testing.T) {
	db := &database{}
	svc := startService(t, db)
	ready := t.Name() != ""
	_ = ready && svc.Shutdown() == nil
	db.Close() // want "register resource cleanup"
	db2 := &database{}
	svc2 := startService(t, db2)
	_ = ready || svc2.Shutdown() == nil
	defer db2.Close() // want "register resource release with t.Cleanup before calling the helper"
}

func TestConditionalStopInCleanup(t *testing.T) {
	db := &database{}
	svc := startService(t, db)
	ready := t.Name() != ""
	t.Cleanup(func() { _ = ready && svc.Shutdown() == nil; db.Close() }) // want "register resource cleanup"
}

func TestStopInLeftOperand(t *testing.T) {
	db := &database{}
	svc := startService(t, db)
	ready := t.Name() != ""
	_ = svc.Shutdown() == nil && ready
	defer db.Close()
}

func TestConditionalReleaseInCleanup(t *testing.T) {
	db := &database{}
	ready := t.Name() != ""
	startWorker(t, db)
	t.Cleanup(func() { _ = ready && db.Close() == nil }) // want "register resource cleanup"
}

func TestConditionalReleaseInDefer(t *testing.T) {
	ready := t.Name() != ""
	db2 := &database{}
	svc := startService(t, db2)
	defer func() { _ = ready && db2.Close() == nil; svc.Stop() }() // want "register resource release with t.Cleanup before calling the helper"
}
