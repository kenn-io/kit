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
	db4 := &database{}
	startWorker(t, db4)
	t.Cleanup(func() { db4.Close() }) // want "register resource cleanup"
	db5 := &database{}
	startWorker(t, db5)
	defer func() { db5.Close() }() // want "register resource release with t.Cleanup before calling the helper"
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
	t.Cleanup(func() { t.Log(db) })
}

func TestCleanupArgumentIsNotBackgroundUse(t *testing.T) {
	db := &database{}
	logDuringCleanup(t, db)
	defer db.Close()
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

func TestUncalledNestedCleanup(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	t.Cleanup(func() { callback := func() { _ = db.Close() }; _ = callback })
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

func TestParenthesizedRelease(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	defer (db.Close)() // want "register resource release with t.Cleanup before calling the helper"
}

func TestStoppedBeforeRelease(t *testing.T) {
	db := &database{}
	svc := startAliasedService(t, db)
	svc.Stop()
	defer db.Close()
}

func TestStopAfterDirectRelease(t *testing.T) {
	db := &database{}
	svc := startAliasedService(t, db)
	db.Close() // want "register resource cleanup"
	svc.Stop()
}

func TestStopInDeferredRelease(t *testing.T) {
	db := &database{}
	svc := startAliasedService(t, db)
	defer func() { svc.Stop(); db.Close() }()
}

func TestStopAfterDeferredRelease(t *testing.T) {
	db := &database{}
	svc := startAliasedService(t, db)
	defer func() { db.Close(); svc.Stop() }() // want "register resource release with t.Cleanup before calling the helper"
}

func TestStoppedInCleanup(t *testing.T) {
	db := &database{}
	svc := startAliasedService(t, db)
	t.Cleanup(func() { svc.Stop(); db.Close() })
}

func TestBodyStopAfterDeferredClosure(t *testing.T) {
	db := &database{}
	svc := startAliasedService(t, db)
	defer func() { db.Close() }()
	svc.Stop()
}

func TestResourceCloseIsNotStop(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	db.Close()       // want "register resource cleanup"
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
}

func TestParenthesizedClosure(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	defer (func() { db.Close() })() // want "register resource release with t.Cleanup before calling the helper"
}

func TestUnrelatedClose(t *testing.T) {
	db, other := &database{}, &database{}
	startWorker(t, db)
	other.Close()
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
}

func TestDirectRelease(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	db.Close() // want "register resource cleanup"
}

func TestDirectReleaseBeforeStart(t *testing.T) {
	db := &database{}
	db.Close()
	startWorker(t, db)
}

func TestDirectReleaseAfterStop(t *testing.T) {
	db := &database{}
	svc := startAliasedService(t, db)
	svc.Stop()
	db.Close()
}

func (*cleanupService) Shutdown() error { return nil }

func TestWrappedStopBeforeRelease(t *testing.T) {
	db := &database{}
	svc := startAliasedService(t, db)
	require.NoError(t, svc.Shutdown())
	defer db.Close()
}

func TestWrappedStopInCleanup(t *testing.T) {
	db := &database{}
	svc := startAliasedService(t, db)
	t.Cleanup(func() { require.NoError(t, svc.Shutdown()); db.Close() })
}

func TestUnreachableCleanupRelease(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	t.Cleanup(func() {
		if false {
			db.Close()
		}
	})
}
