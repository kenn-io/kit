package a

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

type db struct{}

func (*db) Close() error                 { return nil }
func start(t testing.TB, d *db) error    { t.Cleanup(func() {}); return nil }
func startDir(t *testing.T, path string) { t.Cleanup(func() {}) }

type manager struct{}

func (*manager) start(t *testing.T, d *db) { t.Cleanup(func() {}) }

func TestDeferred(t *testing.T) {
	d := &db{}
	defer d.Close() // want "register resource release with t.Cleanup before calling the helper"
	err := start(t, d)
	_ = err
}
func TestDirectory(t *testing.T) {
	dir := t.TempDir()
	defer os.RemoveAll(dir) // want "register resource release with t.Cleanup before calling the helper"
	startDir(t, filepath.Join(dir, "data"))
}
func TestCleanup(t *testing.T) {
	early := &db{}
	t.Cleanup(func() { _ = early.Close() })
	require.NoError(t, start(t, early))
	late := &db{}
	start(t, late)
	t.Cleanup(func() { require.NoError(t, late.Close()) }) // want "register resource cleanup before starting the component"
	other := &db{}
	(&manager{}).start(t, other)
	t.Cleanup(func() { _ = other.Close() }) // want "register resource cleanup before starting the component"
}
func twoTests(t, child *testing.T) {
	d := &db{}
	start(child, d)
	defer d.Close()
}

type resource struct{}

func (*resource) Close()                      {}
func startResource(t *testing.T, r *resource) { t.Cleanup(func() {}) }
func TestMethodValue(t *testing.T) {
	r := &resource{}
	startResource(t, r)
	t.Cleanup(r.Close) // want "register resource cleanup before starting the component"
}
func TestDeferredClosure(t *testing.T) {
	d := &db{}
	start(t, d)
	defer func() { _ = d.Close() }() // want "register resource release with t.Cleanup before calling the helper"
}
