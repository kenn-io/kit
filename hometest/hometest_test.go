package hometest_test

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/hometest"
)

func TestIsolate(t *testing.T) {
	outside := t.TempDir()
	for _, name := range []string{
		"HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA",
		"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME",
	} {
		t.Setenv(name, outside)
	}

	home := hometest.Isolate(t)

	for name, dir := range map[string]func() (string, error){
		"home":   os.UserHomeDir,
		"config": os.UserConfigDir,
		"cache":  os.UserCacheDir,
	} {
		got, err := dir()
		require.NoError(t, err, name)
		rel, err := filepath.Rel(home, got)
		require.NoError(t, err, name)
		assert.False(t, strings.HasPrefix(rel, ".."), "%s directory %s is outside %s", name, got, home)
	}
	for _, name := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		assert.Empty(t, os.Getenv(name), name)
	}
	if runtime.GOOS == "windows" {
		assert.Equal(t, home, os.Getenv("HOMEDRIVE")+os.Getenv("HOMEPATH"))
	}
}
