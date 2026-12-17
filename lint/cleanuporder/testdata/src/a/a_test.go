package a

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"fixturetest"
)

type agent struct {
	recordPath string
	wg         sync.WaitGroup
}

// newAgent registers a cleanup that waits for background saves.
func newAgent(t *testing.T) *agent {
	a := &agent{}
	t.Cleanup(a.wg.Wait)
	return a
}

func openDB(t *testing.T) *DB {
	db, _ := Open(t.TempDir())
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// The directory is created after the agent, so Go removes it first.
func TestLateTempDir(t *testing.T) {
	a := newAgent(t)
	a.recordPath = filepath.Join(t.TempDir(), "session.json") // want `t.TempDir is called after the cleanup registered at line 33 for a, so Go removes the directory while a still uses it; call t.TempDir before line 33`
}

func TestTempDirFirst(t *testing.T) {
	recordPath := filepath.Join(t.TempDir(), "session.json")
	a := newAgent(t)
	a.recordPath = recordPath
}

func TestLateTempDirThroughVariable(t *testing.T) {
	w := fixturetest.Indirect(t)
	dir := t.TempDir() // want `t.TempDir is called after the cleanup registered at line 44 for w`
	w.Dir = dir
}

func TestLateTempDirInLiteral(t *testing.T) {
	srv := &Server{}
	t.Cleanup(srv.Close)
	*srv = Server{dir: t.TempDir()} // want `t.TempDir is called after the cleanup registered at line 51 for srv`
}

// A defer runs before every cleanup, so the store closes under the server.
func TestDeferClosesBeforeCleanupStops(t *testing.T) {
	db, _ := Open(t.TempDir())
	defer db.Close() // want `defer releases db before the cleanup registered at line 60 stops srv, which uses it; release it in a t.Cleanup registered before line 60`
	srv := NewServer(db)
	t.Cleanup(srv.Close)
}

func TestDeferInLiteral(t *testing.T) {
	db, _ := Open(t.TempDir())
	defer func() { _ = db.Close() }() // want `defer releases db before the cleanup registered at line 67`
	srv := NewServer(db)
	t.Cleanup(func() { srv.Close() })
}

func TestCleanupClosesFirst(t *testing.T) {
	db, _ := Open(t.TempDir())
	t.Cleanup(func() { _ = db.Close() })
	srv := NewServer(db)
	t.Cleanup(srv.Close)
}

func TestCleanupClosesTooLate(t *testing.T) {
	db, _ := Open(t.TempDir())
	srv := NewServer(db)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _ = db.Close() }) // want `this cleanup releases db before the cleanup registered at line 80 stops srv, which uses it; register it before line 80`
}

func TestHelperOpensTooLate(t *testing.T) {
	srv := &Server{}
	t.Cleanup(srv.Close)
	db := openDB(t) // want `openDB\(\) registers a cleanup that runs before the cleanup registered at line 86 stops srv, which uses db; call it before line 86`
	srv.db = db
}

func TestHelperOpensFirst(t *testing.T) {
	db := openDB(t)
	srv := NewServer(db)
	t.Cleanup(srv.Close)
}

// A goroutine that writes into the directory, waited on by an earlier cleanup.
func TestGoroutineWaitedTooEarly(t *testing.T) {
	done := make(chan struct{})
	t.Cleanup(func() { <-done })
	dir := t.TempDir() // want `t.TempDir is called after the cleanup registered at line 100 for done`
	go func() {
		defer close(done)
		_ = os.WriteFile(filepath.Join(dir, "x"), nil, 0o600)
	}()
}

func TestServeReceiver(t *testing.T) {
	srv := &Server{}
	t.Cleanup(srv.Close)
	db := openDB(t) // want `openDB\(\) registers a cleanup that runs before the cleanup registered at line 110 stops srv, which uses db`
	go srv.Serve(t.Context(), db)
}

// Negative cases.

// A path a method consumes during the call is not kept by the receiver.
func TestMethodConsumesPath(t *testing.T) {
	srv := &Server{}
	t.Cleanup(srv.Close)
	_ = srv.Publish(filepath.Join(t.TempDir(), "pack"))
}

// A cleanup that restores a package variable owns it; the restore is not a component.
func TestRestorePackageVar(t *testing.T) {
	old := Home
	t.Cleanup(func() { Home = old })
	Home = t.TempDir()
}

// A string read from a server is not the server.
func TestServerURL(t *testing.T) {
	srv := &Server{}
	defer srv.Close()
	p := &Proxy{upstream: srv.dir + "/x"}
	t.Cleanup(func() { _ = p.Close() })
}

// Closing a value its own helper registered a cleanup for is the owner's order.
func TestCloseOwnHelperResult(t *testing.T) {
	db := openDB(t)
	defer db.Close()
}

// Canceling a context is how a component is told to stop.
func TestDeferCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := &Server{}
	t.Cleanup(srv.Close)
	go srv.Serve(ctx, nil)
}

// Defers among themselves are not ordered by this check.
func TestDeferOrder(t *testing.T) {
	srv := &Server{}
	defer srv.Close()
	db, _ := Open(t.TempDir())
	defer db.Close()
	srv.db = db
}

// A helper that only creates a directory registers no stop.
func TestScratchHelper(t *testing.T) {
	dir := fixturetest.Scratch(t)
	w := &fixturetest.Worker{Dir: dir}
	_ = w
}

// Subtest cleanups run when the subtest ends, before the parent's.
func TestSubtest(t *testing.T) {
	w := fixturetest.NewWorker(t)
	t.Run("sub", func(t *testing.T) {
		dir := t.TempDir()
		_ = dir
	})
	_ = w
}

type tb interface {
	Cleanup(func())
	TempDir() string
}

// A local interface with the testing signatures counts too.
func helperOnInterface(t tb) {
	srv := &Server{}
	t.Cleanup(srv.Close)
	srv.dir = t.TempDir() // want `t.TempDir is called after the cleanup registered at line 188 for srv`
}

// A callback passed to a method runs during the call.
func TestCallbackConsumed(t *testing.T) {
	srv := &Server{}
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	srv.Handle(func() { _ = os.WriteFile(filepath.Join(dir, "x"), nil, 0o600) })
}

// Reopening into the same variable: the cleanup closes the new value.
func TestReopenedVariable(t *testing.T) {
	db, _ := Open(t.TempDir())
	srv := NewServer(db)
	t.Cleanup(srv.Close)
	db, _ = Open(t.TempDir())
	t.Cleanup(func() { _ = db.Close() })
}

// A task handed to a WaitGroup runs in the background until Wait returns.
func TestWaitGroupTask(t *testing.T) {
	var wg sync.WaitGroup
	t.Cleanup(wg.Wait)
	dir := t.TempDir() // want `t.TempDir is called after the cleanup registered at line 212 for wg`
	wg.Go(func() { _ = os.WriteFile(filepath.Join(dir, "x"), nil, 0o600) })
}

func captureOutput(t *testing.T, run func()) string {
	t.Cleanup(func() {})
	run()
	return ""
}

// A helper returning only a string consumed its callback during the call.
func TestCaptureHelper(t *testing.T) {
	db, _ := Open(t.TempDir())
	defer db.Close()
	_ = captureOutput(t, func() { _ = db })
}

// A function value runs only when called.
func TestFuncValueIsNotAComponent(t *testing.T) {
	srv := &Server{}
	release := func() { srv.Close() }
	t.Cleanup(release)
	t.Cleanup(srv.Close)
}

// Reassigning a component variable later must not hide a bug on the earlier value.
func TestReassignedComponentKeepsEarlierUse(t *testing.T) {
	db, _ := Open(t.TempDir())
	srv := NewServer(db)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _ = db.Close() }) // want `this cleanup releases db before the cleanup registered at line 242 stops srv, which uses it; register it before line 242`
	srv = NewServer(db)
	_ = srv
}

// Registrations in mutually exclusive branches never both run.
func TestMutuallyExclusiveIfElse(t *testing.T) {
	db, _ := Open(t.TempDir())
	srv := NewServer(db)
	if len(t.Name()) > 0 {
		t.Cleanup(srv.Close)
	} else {
		t.Cleanup(func() { _ = db.Close() })
	}
}

func TestMutuallyExclusiveSwitch(t *testing.T) {
	db, _ := Open(t.TempDir())
	srv := NewServer(db)
	switch t.Name() {
	case "a":
		t.Cleanup(srv.Close)
	case "b":
		defer db.Close()
	}
}

func startWithDB(t *testing.T, db *DB) *Server {
	srv := NewServer(db)
	t.Cleanup(srv.Close)
	return srv
}

// Inner helper call runs before outer helper call, so db closes after srv stops.
func TestNestedHelperCallOrder(t *testing.T) {
	_ = startWithDB(t, openDB(t))
}

// The first TempDir already registered cleanup for the shared parent.
func TestSharedTempDirParent(t *testing.T) {
	_ = t.TempDir()
	w := newAgent(t)
	w.recordPath = t.TempDir()
}

func TestConditionalTempDir(t *testing.T) {
	if testing.Short() {
		_ = t.TempDir()
	}
	w := newAgent(t)
	w.recordPath = t.TempDir() // want "t.TempDir is called after"
}

func TestDerivedDirectory(t *testing.T) {
	w := newAgent(t)
	dir := t.TempDir() // want "t.TempDir is called after"
	dir = filepath.Join(dir, "sub")
	w.recordPath = dir
}

func startWorker(t *testing.T, db *DB) {
	srv := NewServer(db)
	t.Cleanup(srv.Close)
}

func TestVoidWorker(t *testing.T) {
	db, _ := Open(t.TempDir())
	defer db.Close() // want "defer releases db"
	startWorker(t, db)
}

func TestDeferredRegistration(t *testing.T) {
	srv := &Server{}
	defer t.Cleanup(srv.Close)
	srv.dir = t.TempDir()
}

func TestDeferredReleaseRegistration(t *testing.T) {
	db, _ := Open(t.TempDir())
	defer t.Cleanup(func() { _ = db.Close() }) // want "this cleanup releases db"
	srv := NewServer(db)
	t.Cleanup(srv.Close)
}

func TestDeferredArguments(t *testing.T) {
	db, _ := Open(t.TempDir())
	defer func(*Server) {}(startWithDB(t, db))
	defer db.Close() // want "defer releases db"
}

func TestOpaqueCleanupFunction(t *testing.T) {
	db, release := withRelease()
	srv := NewServer(db)
	t.Cleanup(srv.Close)
	t.Cleanup(release) // No visible operation identifies the released resource.
}

func withRelease() (*DB, func()) {
	db := &DB{}
	return db, func() { _ = db.Close() }
}

func TestFallthroughStopsAtBreak(t *testing.T) {
	db, _ := Open(t.TempDir())
	srv := NewServer(db)
	switch t.Name() {
	case "a":
		t.Cleanup(srv.Close)
		fallthrough
	case "b":
		t.Log("b")
	case "c":
		defer db.Close()
	}
}

func (s *Server) Stop() bool { s.Close(); return true }

func TestStopReturnsBool(t *testing.T) {
	db, _ := Open(t.TempDir())
	srv := NewServer(db)
	t.Cleanup(func() { srv.Stop() })
	defer db.Close() // want "defer releases db"
}

func (db *DB) Remove(key string) {}

func TestRemoveItem(t *testing.T) {
	db, _ := Open(t.TempDir())
	srv := NewServer(db)
	t.Cleanup(srv.Close)
	defer db.Remove("key")
}

func TestMultipleReleases(t *testing.T) {
	db, _ := Open(t.TempDir())
	srv := NewServer(db)
	other := &Server{}
	t.Cleanup(func() { srv.Close(); other.Close() })
	defer func() { other.Close(); _ = db.Close() }() // want "defer releases db"
}

type config struct{ path string }

func byValue(cfg config) *Server { return &Server{dir: cfg.path} }

type watcher struct{ cfg *config }

func byPointer(cfg *config) *watcher { return &watcher{cfg} }
func (w *watcher) Close()            {}

func TestConfigCopy(t *testing.T) {
	cfg := config{}
	srv := byValue(cfg)
	t.Cleanup(srv.Close)
	cfg.path = t.TempDir()
}

func TestIndirectConfigPointer(t *testing.T) {
	cfg := config{}
	srv := byPointer(&cfg)
	t.Cleanup(srv.Close)
	cfg.path = t.TempDir() // The worker takes a config, not the directory directly.
}

func TestCapturedServer(t *testing.T) {
	srv := &Server{}
	t.Cleanup(func() { srv.Close() })
	db, _ := Open("db")
	srv = NewServer(db)
	defer db.Close() // want "defer releases db"
}

func TestCapturedDirectory(t *testing.T) {
	dir := "old"
	w := newAgent(t)
	w.recordPath = dir
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	dir = "new"
}

func TestCapturedRelease(t *testing.T) {
	db, _ := Open("old")
	defer func() { _ = db.Close() }() // want "defer releases db"
	db, _ = Open("new")
	srv := NewServer(db)
	t.Cleanup(srv.Close)
}

func TestImmediateRelease(t *testing.T) {
	db, _ := Open("old")
	defer db.Close()
	db, _ = Open("new")
	srv := NewServer(db)
	t.Cleanup(srv.Close)
}

func TestDirectoryAlreadyOwnedByTest(t *testing.T) {
	db := openDB(t)
	srv := NewServer(db)
	t.Cleanup(srv.Close)
	srv.dir = t.TempDir()
}

func TestDirectoryOnDifferentTest(t *testing.T) {
	t.Run("child", func(child *testing.T) {
		db := openDB(t)
		srv := NewServer(db)
		child.Cleanup(srv.Close)
		srv.dir = child.TempDir() // want "t.TempDir is called after"
	})
}

func TestLateDirectoryHelper(t *testing.T) {
	srv := &Server{}
	t.Cleanup(srv.Close)
	_ = openDB(t)
	srv.dir = t.TempDir() // want "t.TempDir is called after"
}

func TestRestoreLocalConfig(t *testing.T) {
	cfg := &config{}
	saved := cfg
	t.Cleanup(func() { cfg = saved })
	cfg = &config{path: t.TempDir()}
}

func TestRepeatedHelperCleanup(t *testing.T) {
	db := openDB(t)
	t.Cleanup(func() { _ = db.Close() })
	db = openDB(t)
}

func newFixture(t *testing.T) *Server {
	srv := &Server{dir: t.TempDir()}
	t.Cleanup(srv.Close)
	return srv
}

func wrapFixture(t *testing.T) *Server { return newFixture(t) }

func TestSameHelperCreatesDirectoryFirst(t *testing.T) {
	srv := wrapFixture(t)
	srv.dir = t.TempDir()
}

func lateSetup(t *testing.T) *Server {
	srv := &Server{}
	t.Cleanup(srv.Close)
	_ = t.TempDir()
	return srv
}

func TestSameHelperRegistersStopFirst(t *testing.T) {
	srv := lateSetup(t)
	srv.dir = t.TempDir() // want "t.TempDir is called after"
}

func scratch(t *testing.T) string { return t.TempDir() }

func TestDirectoryOnlyHelper(t *testing.T) {
	_ = scratch(t)
	srv := &Server{}
	t.Cleanup(srv.Close)
	srv.dir = t.TempDir()
}

func optionalSetup(t *testing.T) {
	if testing.Short() {
		return
	}
	_ = t.TempDir()
	t.Cleanup(func() {})
}

func TestHelperMaySkipDirectory(t *testing.T) {
	optionalSetup(t)
	srv := &Server{}
	t.Cleanup(srv.Close)
	srv.dir = t.TempDir() // want "t.TempDir is called after"
}

// Closing a field does not stop the object that contains it.
func newEnvironment(t *testing.T) *Server {
	env := &Server{db: &DB{}}
	t.Cleanup(func() { _ = env.db.Close() })
	return env
}

func TestUnrelatedCleanup(t *testing.T) {
	env := newEnvironment(t)
	env.dir = t.TempDir()
}

type wrapper struct{ server *Server }

func (*wrapper) Close() {}

func TestDirectDependenciesOnly(t *testing.T) {
	db := &DB{}
	defer db.Close()
	srv := NewServer(db)
	w := &wrapper{srv}
	t.Cleanup(w.Close)
}

func TestCombinedCleanup(t *testing.T) {
	db := &DB{}
	srv := NewServer(db)
	t.Cleanup(func() { srv.Close(); _ = db.Close() })
	defer db.Close() // want "defer releases db"
}

func TestParentResource(t *testing.T) {
	t.Run("child", func(child *testing.T) {
		srv := &Server{}
		child.Cleanup(srv.Close)
		srv.dir = t.TempDir()
		srv.db = openDB(t)
	})
	t.Run("same test", func(child *testing.T) {
		srv := &Server{}
		child.Cleanup(srv.Close)
		srv.dir = child.TempDir() // want "t.TempDir is called after"
		srv.db = openDB(child)    // want "openDB.*registers a cleanup"
	})
}

func wrappedAgent(t *testing.T) *agent {
	a := newAgent(t)
	_ = t.TempDir()
	return a
}

func TestWrapperOrder(t *testing.T) {
	a := wrappedAgent(t)
	a.recordPath = t.TempDir() // want "t.TempDir is called after"
}

func newPair(t *testing.T) (*agent, *agent) {
	first, second := &agent{}, &agent{}
	t.Cleanup(func() { first.wg.Wait() })
	return first, second
}

func firstAgent(t *testing.T) *agent {
	first, _ := newPair(t)
	return first
}

func TestOnlyFirstResultIsWaitedOn(t *testing.T) {
	first, second := newPair(t)
	first.recordPath = t.TempDir() // want "t.TempDir is called after"
	second.recordPath = t.TempDir()
}

func TestForwardFirstResult(t *testing.T) {
	a := firstAgent(t)
	a.recordPath = filepath.Join(t.TempDir(), "log") // want "t.TempDir is called after"
}
