package a

import (
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/stretchr/testify/require"
	"testing"
	"testing/synctest"
)

type agent struct{ path string }

func newAgent(t *testing.T) *agent { t.Cleanup(func() {}); return &agent{} }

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
	db2 := &database{}
	startWorker(t, db2)
	defer db2.Close() // want "use t.Cleanup instead of defer"
	db3 := &database{}
	t.Cleanup(func() { db3.Close() })
	startWorker(t, db3)
	db4 := &database{}
	startWorker(t, db4)
	t.Cleanup(func() { db4.Close() }) // want "register resource cleanup"
	_ = t.TempDir()
	_ = os.RemoveAll
	synctest.Test(t, func(t *testing.T) {
		a := newAgent(t)
		a.path = t.TempDir() // want "create the temporary directory"
	})
}
func TestGood(t *testing.T) { dir := t.TempDir(); a := newAgent(t); a.path = dir }
func TestMore(t *testing.T) {
	a := newAgent(t)
	dir := t.TempDir() // want "create the temporary directory"
	a.path = filepath.Join(dir, "x")
	t.Cleanup(func() { os.RemoveAll(dir) }) // want "register resource cleanup"
	db := &database{}
	startWorker(t, db)
	db = &database{}
	defer db.Close()
	if true {
		t.Cleanup(func() { db.Close() })
	}
}

func TestHelperInOtherFile(t *testing.T) {
	a := newOtherAgent(t)
	a.path = t.TempDir() // want "create the temporary directory"
}
func startPath(t *testing.T, dir string) { t.Cleanup(func() { _ = dir }) }
func TestPathRelease(t *testing.T) {
	dir := t.TempDir()
	defer os.RemoveAll(dir) // want "use t.Cleanup instead of defer"
	startPath(t, dir)
}
func conditional(t *testing.T) *agent {
	if true {
		t.Cleanup(func() {})
	}
	return &agent{}
}
func TestConditional(t *testing.T) { a := conditional(t); a.path = t.TempDir() }

func TestDeclarations(t *testing.T) {
	var a = newAgent(t)
	var dir = t.TempDir() // want "create the temporary directory"
	a.path = dir
}

func TestReassignedField(t *testing.T) {
	a := newAgent(t)
	a.path = t.TempDir()
	a.path = "unused"
}

func TestJoinNameIsNotResource(t *testing.T) {
	a := newAgent(t)
	name := "file"
	a.path = filepath.Join(t.TempDir(), name) // want "create the temporary directory"
	defer os.RemoveAll(name)
}

func TestIgnoredCloseError(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	t.Cleanup(func() { _ = db.Close() }) // want "register resource cleanup"
}

func (*agent) Close() error { return nil }
func TestComponentClose(t *testing.T) {
	a := newAgent(t)
	t.Cleanup(func() { _ = a.Close() })
}

func TestPathPassedThroughJoin(t *testing.T) {
	dir := t.TempDir()
	defer os.RemoveAll(dir) // want "use t.Cleanup instead of defer"
	startPath(t, filepath.Join(dir, "child"))
}

func registerLog(t *testing.T, db *database) { t.Cleanup(func() {}) }
func TestIndependentCleanup(t *testing.T) {
	db := &database{}
	registerLog(t, db)
	defer db.Close()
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
	t.Cleanup(func() { require.NoError(t, db.Close()) }) // want "register resource cleanup"
}
func TestMultipleStatements(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	t.Cleanup(func() { t.Log("closing"); _ = db.Close() }) // want "register resource cleanup"
}
func TestDeferredClosure(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	defer func() { db.Close() }() // want "use t.Cleanup instead of defer"
}
func TestInlineWorker(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _, _ = os.Stat(dir) }()
	t.Cleanup(wg.Wait)
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
}

func TestUncalledNestedCleanup(t *testing.T) {
	db := &database{}
	startWorker(t, db)
	t.Cleanup(func() { callback := func() { _ = db.Close() }; _ = callback })
}

func startTB(t testing.TB, db *database) { t.Cleanup(func() { _ = db }) }
func testTB(t testing.TB) {
	db := &database{}
	startTB(t, db)
	t.Cleanup(func() { _ = db.Close() }) // want "register resource cleanup"
}

func registerLogBlank(t *testing.T, _ *database) { t.Cleanup(func() {}) }
func TestUnusedBlankParameter(t *testing.T) {
	db := &database{}
	registerLogBlank(t, db)
	defer db.Close()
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

type workerServer struct{}

func (*workerServer) Start(t *testing.T, db *database) {
	t.Cleanup(func() { _ = db })
}

func TestMethodExpression(t *testing.T) {
	server := &workerServer{}
	db := &database{}
	(*workerServer).Start(server, t, db)
	t.Cleanup(func() { _ = db.Close() }) // want "register resource cleanup"
}

func TestBoundMethodExpression(t *testing.T) {
	server := &workerServer{}
	db := &database{}
	start := (*workerServer).Start
	start(server, t, db)
	t.Cleanup(func() { _ = db.Close() }) // want "register resource cleanup"
}

func TestResourceAliasOutsideScope(t *testing.T) {
	db := &database{}
	alias := db
	startWorker(t, alias)
	defer db.Close()
}

func TestDerivedPathOutsideScope(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	startPath(t, child)
	defer os.RemoveAll(root)
}

type unrelatedHolder struct{ db *database }

func logWithBackground(t *testing.T, db *database) {
	var holder unrelatedHolder
	holder.db = db
	unrelated := &database{}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _ = unrelated }()
	t.Cleanup(wg.Wait)
}

func TestSynchronousFieldAssignment(t *testing.T) {
	db := &database{}
	logWithBackground(t, db)
	defer db.Close()
}
