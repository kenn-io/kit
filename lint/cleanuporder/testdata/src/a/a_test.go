package a

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
)

type agent struct{ path string }

func newAgent(t *testing.T) *agent { t.Cleanup(func() {}); return &agent{} }

type database struct{}

func (*database) Close() error               { return nil }
func startWorker(t *testing.T, db *database) { t.Cleanup(func() {}) }
func TestOrder(t *testing.T) {
	a := newAgent(t)
	a.path = filepath.Join(t.TempDir(), "s.json") // want "create the temporary directory"
	b := newAgent(t)
	b.path = strings.ToUpper(t.TempDir())
	db := &database{}
	defer db.Close() // want "register resource cleanup"
	startWorker(t, db)
	db2 := &database{}
	startWorker(t, db2)
	defer db2.Close() // want "register resource cleanup"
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
func startPath(t *testing.T, dir string) { t.Cleanup(func(){}) }
func TestPathRelease(t *testing.T) {
 dir := t.TempDir()
 defer os.RemoveAll(dir) // want "register resource cleanup"
 startPath(t, dir)
}
func conditional(t *testing.T) *agent { if true { t.Cleanup(func(){}) }; return &agent{} }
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
 t.Cleanup(func(){ _ = db.Close() }) // want "register resource cleanup"
}

func (*agent) Close() error { return nil }
func TestComponentClose(t *testing.T) {
 a := newAgent(t)
 t.Cleanup(func() { _ = a.Close() })
}

func TestPathPassedThroughJoin(t *testing.T) {
 dir := t.TempDir()
 defer os.RemoveAll(dir) // want "register resource cleanup"
 startPath(t, filepath.Join(dir, "child"))
}
