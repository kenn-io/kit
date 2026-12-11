package a

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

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
	b := newAgent(t)
	b.path = strings.ToUpper(t.TempDir())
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
	a := newAgent(t)
	name := "file"
	a.path = filepath.Join(t.TempDir(), name) // want "create the temporary directory"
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
	t.Cleanup(func() { t.Log("closing"); require.NoError(t, db.Close()) }) // want "register resource cleanup"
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

func startReturning(t *testing.T, db *database) *database {
	t.Cleanup(func() { _ = db })
	return db
}

func TestVarComponent(t *testing.T) {
	db := &database{}
	var worker = startReturning(t, db)
	_ = worker
	db.Close() // want "use t.Cleanup"
}

func TestDirectReleases(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	db.Close()     // want "use t.Cleanup"
	_ = db.Close() // want "use t.Cleanup"
	dir := t.TempDir()
	startPath(t, dir)
	err := os.RemoveAll(dir) // want "use t.Cleanup"
	_ = err
	var err2 = os.RemoveAll(dir) // want "use t.Cleanup"
	_ = err2
}

func TestDeferredClosureWithLogging(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	defer func() { t.Log("closing"); db.Close() }() // want "use t.Cleanup instead of defer"
}

func TestVarTempField(t *testing.T) {
	var a = newAgent(t)
	var dir = t.TempDir() // want "create the temporary directory"
	a.path = filepath.Join(dir, "s.json")
}

func TestAliasOutsideScope(t *testing.T) {
	db := &database{}
	alias := db
	startWorker(t, alias)
	defer db.Close()
}

func TestInlineJoinRoot(t *testing.T) {
	dir := "relative-root"
	startPath(t, filepath.Join(dir, "child"))
	os.RemoveAll(dir) // want "use t.Cleanup"
}

func TestDirectReleaseBeforeStart(t *testing.T) {
	db := &database{}
	db.Close()
	startWorker(t, db)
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
	inactive.Close()
	active.Close() // want "use t.Cleanup"
}

func startSelectedVar(t *testing.T, active, inactive *database) {
	var a, b = active, inactive
	_ = b
	t.Cleanup(func() { _ = a })
}

func TestIndependentDeclaredResources(t *testing.T) {
	active, inactive := &database{}, &database{}
	startSelectedVar(t, active, inactive)
	inactive.Close()
	active.Close() // want "use t.Cleanup"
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
	inactive.Close() // want "use t.Cleanup"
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

func TestMultipleHelperDeclarations(t *testing.T) {
	var first, second = newAgent(t), newAgent(t)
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

func TestStandaloneTempDirAlreadyRegistered(t *testing.T) {
	t.TempDir()
	a := newAgent(t)
	a.path = t.TempDir()
}

func parentAndChildTemp(parent, child *testing.T) {
	parent.TempDir()
	a := newAgent(child)
	a.path = child.TempDir() // want "create the temporary directory"
}
