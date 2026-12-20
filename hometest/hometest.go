// Package hometest points a test's home directory at an empty temporary one.
package hometest

import (
	"path/filepath"
	"testing"
)

// Isolate points the home, config, cache, data, and state directories at a new
// temporary directory for the rest of the test, and returns that directory. It
// sets the variables read on Linux, macOS, and Windows, and empties the XDG
// base directory variables so they fall back under HOME.
//
// Isolate changes the process environment, so it cannot be used in a test that
// calls t.Parallel or has a parallel parent. Tool-specific overrides such as
// CODEX_HOME and GIT_CONFIG_GLOBAL are left for the caller to set.
//
// If GOPATH, GOMODCACHE, or GOCACHE are unset, Go derives them from these
// directories, so a go command run afterward starts with empty caches inside
// the temporary directory. Go writes the module cache read-only, so cleanup
// fails if that command downloads a module; set GOMODCACHE first or pass
// -modcacherw. Settings saved with `go env -w` are not seen either.
func Isolate(tb testing.TB) string {
	tb.Helper()
	home := tb.TempDir()
	drive := filepath.VolumeName(home)
	tb.Setenv("HOME", home)
	tb.Setenv("USERPROFILE", home)
	tb.Setenv("HOMEDRIVE", drive)
	tb.Setenv("HOMEPATH", home[len(drive):])
	tb.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	tb.Setenv("LOCALAPPDATA", filepath.Join(home, "AppData", "Local"))
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		tb.Setenv(name, "")
	}
	return home
}
