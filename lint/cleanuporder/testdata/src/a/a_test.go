package a

import (
	"os"
	"path/filepath"
	"sync"

	"b"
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

func TestNestedHelperCall(t *testing.T) {
	db := &database{}
	require.NoError(t, startWithError(t, db))
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
}

func TestUncalledNestedHelper(t *testing.T) {
	db := &database{}
	_ = func() { startWorker(t, db) }
	defer db.Close()
}

func startWithBool(t *testing.T, db *database) bool {
	t.Cleanup(func() { _ = db })
	return true
}

func TestShortCircuitedHelper(t *testing.T) {
	db := &database{}
	_ = false && startWithBool(t, db)
	_ = true || startWithBool(t, db)
	defer db.Close()
}

func TestOrder(t *testing.T) {
	db := &database{}
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
	startWorker(t, db)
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
	t.Cleanup(func() { t.Log("closing"); require.NoError(t, db.Close(), "close database") }) // want "register resource cleanup"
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
	var service = startAliasedService(t, db)
	_ = service
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
	assignedDB := &database{}
	assignedService := startAliasedService(t, assignedDB)
	_ = assignedService
	defer assignedDB.Close() // want "register resource release with t.Cleanup before calling the helper"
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
	declaredActive, declaredInactive := &database{}, &database{}
	startSelectedVar(t, declaredActive, declaredInactive)
	t.Cleanup(func() { _ = declaredInactive.Close() })
	t.Cleanup(func() { _ = declaredActive.Close() }) // want "register resource cleanup"
}

func startSelectedVar(t *testing.T, active, inactive *database) {
	var a, b = active, inactive
	_ = b
	t.Cleanup(func() { _ = a })
}

func newService(db *database) (*cleanupService, error) { return newCleanupService(db), nil }

func startFromConstructor(t *testing.T, db *database) {
	service, err := newService(db)
	_ = err
	t.Cleanup(service.Stop)
}

func TestMultiValueCallConservativelyLinksArguments(t *testing.T) {
	db := &database{}
	startFromConstructor(t, db)
	t.Cleanup(func() { _ = db.Close() }) // want "register resource cleanup"
}

func unusedClosure(t *testing.T, db *database) {
	f := func() { go func() { _ = db }() }
	_ = f
	t.Cleanup(func() {})
}
func TestUnusedClosure(t *testing.T) {
	db := &database{}
	unusedClosure(t, db)
	defer db.Close()
}
func startMany(t *testing.T, dbs ...*database) { t.Cleanup(func() { _ = dbs }) }
func TestVariadic(t *testing.T) {
	a, b := &database{}, &database{}
	startMany(t, a, b)
	t.Cleanup(func() { _ = b.Close() }) // want "register resource cleanup"
}

func multipleTests(parent, child *testing.T) {
	db := &database{}
	startWorker(child, db)
	parent.Cleanup(func() { db.Close() })
}

type holder struct{ db *database }

func TestUnfollowedShapes(t *testing.T) {
	h := &holder{db: &database{}}
	startWorker(t, h.db)
	defer h.db.Close()
	db := &database{}
	startWorker(t, db)
	if true {
		defer db.Close()
	}
	nested := &database{}
	{
		startWorker(t, nested)
	}
	defer nested.Close()
}

func TestOuterTestInSubtest(t *testing.T) {
	t.Run("child", func(child *testing.T) {
		db := &database{}
		startWorker(t, db)
		defer db.Close()
		active := &database{}
		startWorker(child, active)
		defer active.Close() // want "register resource release with t.Cleanup before calling the helper"
	})
}

func TestCrossPackageHelper(t *testing.T) {
	db := &database{}
	b.Start(t, db)
	defer db.Close()
}

type harness struct{}

func (*harness) start(t *testing.T, db *database) { t.Cleanup(func() { _ = db }) }

func TestMethodExpression(t *testing.T) {
	var h harness
	db := &database{}
	(*harness).start(&h, t, db)
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
}

func (*harness) startMany(t *testing.T, dbs ...*database) { t.Cleanup(func() { _ = dbs }) }

func TestMethodExpressionVariadic(t *testing.T) {
	var h harness
	first, second := &database{}, &database{}
	(*harness).startMany(&h, t, first, second)
	defer second.Close() // want "register resource release with t.Cleanup before calling the helper"
}

func TestBoundMethodValue(t *testing.T) {
	var h harness
	db := &database{}
	start := h.start
	start(t, db)
	defer db.Close() // want "register resource release with t.Cleanup before calling the helper"
}
