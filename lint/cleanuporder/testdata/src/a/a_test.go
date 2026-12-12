package a

import (
	"context"
	"os"
	"path/filepath"
	"sync"

	"b"
	"github.com/stretchr/testify/require"
	"testing"
)

type agent struct {
	path string
	done chan struct{}
	bg   sync.WaitGroup
}

func newAgent(t *testing.T) *agent {
	a := &agent{done: make(chan struct{})}
	t.Cleanup(func() { close(a.done); a.bg.Wait() })
	return a
}

type database struct{}

func (*database) Close() error               { return nil }
func startWorker(t *testing.T, db *database) { t.Cleanup(func() { _ = db }) }
func TestOrder(t *testing.T) {
	a := newAgent(t)
	a.path = filepath.Join(t.TempDir(), "s.json") // want "create the temporary directory"
	db := &database{}
	defer db.Close() // want "use t.Cleanup instead of defer"
	startWorker(t, db)
	db3 := &database{}
	t.Cleanup(func() { db3.Close() })
	startWorker(t, db3)
	db4 := &database{}
	startWorker(t, db4)
	t.Cleanup(func() { db4.Close() }) // want "register resource cleanup"
}
func TestGood(t *testing.T)              { dir := t.TempDir(); a := newAgent(t); a.path = dir }
func startPath(t *testing.T, dir string) { t.Cleanup(func() { _ = dir }) }
func conditional(t *testing.T) *agent {
	if true {
		t.Cleanup(func() {})
	}
	return &agent{}
}
func TestConditional(t *testing.T) { a := conditional(t); a.path = t.TempDir() }

func TestJoinNameIsNotResource(t *testing.T) {
	dir := t.TempDir()
	name := "file"
	startPath(t, filepath.Join(dir, name))
	defer os.RemoveAll(name)
}

func TestPathPassedThroughJoin(t *testing.T) {
	dir := t.TempDir()
	defer os.RemoveAll(dir) // want "use t.Cleanup instead of defer"
	startPath(t, filepath.Join(dir, "child"))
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
func TestDeferredClosure(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	defer func() { db.Close() }() // want "use t.Cleanup instead of defer"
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
	defer db.Close() // want "use t.Cleanup instead of defer"
}

func startJoin(t *testing.T, db *database) func() {
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); <-ctx.Done(); _ = db }()
	stop := func() { cancel(); wg.Wait() }
	t.Cleanup(stop)
	return stop
}

func TestStopAndJoinBeforeClose(t *testing.T) {
	db := &database{}
	stop := startJoin(t, db)
	stop()
	db.Close()
}

func startCancelOnly(t *testing.T, db *database) func() {
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-ctx.Done(); _ = db }()
	t.Cleanup(cancel)
	return func() { cancel() }
}

func TestCancelOnlyBeforeClose(t *testing.T) {
	db := &database{}
	stop := startCancelOnly(t, db)
	stop()
	db.Close()
}

type cleanupService struct{ db *database }

func newCleanupService(db *database) *cleanupService { return &cleanupService{db: db} }
func (*cleanupService) Stop()                        {}
func startAliasedService(t *testing.T, db *database) {
	service := newCleanupService(db)
	alias := service
	t.Cleanup(alias.Stop)
}

func TestCleanupThroughLocals(t *testing.T) {
	db := &database{}
	startAliasedService(t, db)
	defer db.Close() // want "use t.Cleanup instead of defer"
}

func TestUncalledNestedCleanup(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	t.Cleanup(func() { callback := func() { _ = db.Close() }; _ = callback })
}

func TestDirectReleases(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	db.Close()
	_ = db.Close()
	dir := t.TempDir()
	startPath(t, dir)
	err := os.RemoveAll(dir)
	_ = err
	var err2 = os.RemoveAll(dir)
	_ = err2
}

func TestDirectReleaseBeforeStart(t *testing.T) {
	db := &database{}
	db.Close()
	startWorker(t, db)
}

func TestReassignedAfterReleaseBeforeStart(t *testing.T) {
	db := &database{}
	db.Close()
	db = &database{}
	startWorker(t, db)
}

func TestVarTempField(t *testing.T) {
	var a = newAgent(t)
	var dir = t.TempDir() // want "create the temporary directory"
	a.path = filepath.Join(dir, "s.json")
}

func newSettings(t *testing.T) *agent {
	t.Cleanup(func() {})
	return &agent{}
}

func TestSynchronousSettings(t *testing.T) {
	settings := newSettings(t)
	settings.path = t.TempDir()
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

func TestTempDirAlreadyRegistered(t *testing.T) {
	_ = t.TempDir()
	a := newAgent(t)
	a.path = t.TempDir()
}

func TestMultipleHelperCalls(t *testing.T) {
	first, second := newAgent(t), newAgent(t)
	first.path = t.TempDir()  // want "create the temporary directory"
	second.path = t.TempDir() // want "create the temporary directory"
}

func TestConditionalTempDirDoesNotEstablishCleanup(t *testing.T) {
	if false {
		_ = t.TempDir()
	}
	a := newAgent(t)
	a.path = t.TempDir() // want "create the temporary directory"
}

func newAgentWithTemp(t *testing.T) *agent {
	t.TempDir()
	a := &agent{done: make(chan struct{})}
	t.Cleanup(func() { close(a.done); a.bg.Wait() })
	return a
}

func TestTempCreatedInsideHelper(t *testing.T) {
	a := newAgentWithTemp(t)
	a.path = t.TempDir()
}

func newAgentWithLateTemp(t *testing.T) *agent {
	a := &agent{done: make(chan struct{})}
	t.Cleanup(func() { close(a.done); a.bg.Wait() })
	t.TempDir()
	return a
}

func TestTempCreatedAfterHelperCleanup(t *testing.T) {
	a := newAgentWithLateTemp(t)
	a.path = t.TempDir() // want "create the temporary directory"
}

func startSelectedVar(t *testing.T, active, inactive *database) {
	var a, b = active, inactive
	_ = b
	t.Cleanup(func() { _ = a })
}

func TestIndependentDeclaredResources(t *testing.T) {
	active, inactive := &database{}, &database{}
	startSelectedVar(t, active, inactive)
	t.Cleanup(func() { _ = inactive.Close() })
	t.Cleanup(func() { _ = active.Close() }) // want "register resource cleanup"
}

func pairDB(a, b *database) (*database, *database) { return a, b }

func startFromPair(t *testing.T, active, inactive *database) {
	a, b := pairDB(active, inactive)
	_ = b
	t.Cleanup(func() { _ = a })
}

func TestMultiValueCallConservativelyLinksArguments(t *testing.T) {
	active, inactive := &database{}, &database{}
	startFromPair(t, active, inactive)
	t.Cleanup(func() { _ = inactive.Close() }) // want "register resource cleanup"
}

func newAgentWithPath(t *testing.T, path string) *agent {
	a := newAgent(t)
	t.Cleanup(func() { _ = a; _ = path })
	return a
}
func TestTempInArgument(t *testing.T) {
	a := newAgentWithPath(t, filepath.Join(t.TempDir(), "x"))
	a.path = t.TempDir()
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
	a := newAgent(child)
	a.path = child.TempDir()
}

type holder struct{ db *database }

func TestUnfollowedShapes(t *testing.T) {
	h := &holder{db: &database{}}
	startWorker(t, h.db)
	h.db.Close()
	db := &database{}
	startWorker(t, db)
	if true {
		db.Close()
	}
	db.Close()
	nested := &database{}
	{
		startWorker(t, nested)
	}
	nested.Close()
}

func TestOuterTestInSubtest(t *testing.T) {
	t.Run("child", func(child *testing.T) {
		db := &database{}
		startWorker(t, db)
		db.Close()
		active := &database{}
		startWorker(child, active)
		active.Close()
	})
}

func TestCrossPackageHelper(t *testing.T) {
	db := &database{}
	b.Start(t, db)
	db.Close()
	active := &database{}
	startWorker(t, active)
	active.Close()
}

func TestVarStart(t *testing.T) {
	db := &database{}
	var worker = startJoin(t, db)
	_ = worker
	defer db.Close() // want "use t.Cleanup instead of defer"
}

func TestTempFromEarlierHelper(t *testing.T) {
	first := newAgentWithLateTemp(t)
	_ = first
	second := newAgent(t)
	second.path = t.TempDir()
}

func TestStoppedBeforeDefer(t *testing.T) {
	db := &database{}
	stop := startJoin(t, db)
	stop()
	defer db.Close() // want "use t.Cleanup instead of defer"
}

type harness struct{}

func (*harness) start(t *testing.T, db *database) { t.Cleanup(func() { _ = db }) }

func TestMethodExpression(t *testing.T) {
	var h harness
	db := &database{}
	(*harness).start(&h, t, db)
	defer db.Close() // want "use t.Cleanup instead of defer"
}

func (*harness) startMany(t *testing.T, dbs ...*database) { t.Cleanup(func() { _ = dbs }) }

func TestMethodExpressionVariadic(t *testing.T) {
	var h harness
	first, second := &database{}, &database{}
	(*harness).startMany(&h, t, first, second)
	defer second.Close() // want "use t.Cleanup instead of defer"
}

func TestBoundMethodValue(t *testing.T) {
	var h harness
	db := &database{}
	start := h.start
	start(t, db)
	defer db.Close() // want "use t.Cleanup instead of defer"
}
