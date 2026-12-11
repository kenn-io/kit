package daemon_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
)

// TestStartDetachedHelper is not a real test: TestStartDetachedRunsChild
// re-executes the test binary with -test.run targeting it so the detached
// child has observable work to do: it copies its stdin into the marker file.
func TestStartDetachedHelper(t *testing.T) {
	marker := os.Getenv("KIT_DAEMON_TEST_MARKER")
	if marker == "" {
		t.Skip("helper process for TestStartDetachedRunsChild")
	}
	input, err := io.ReadAll(os.Stdin)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(marker, input, 0o600))
}

func TestStartDetachedRunsChild(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	dir := t.TempDir()
	marker := filepath.Join(dir, "marker")
	inputPath := filepath.Join(dir, "input")
	require.NoError(t, os.WriteFile(inputPath, []byte("from stdin"), 0o600))
	input, err := os.Open(inputPath)
	require.NoError(t, err)
	defer input.Close()

	err = daemon.StartDetached(t.Context(), daemon.StartDetachedOptions{
		Executable: exe,
		Args:       []string{"-test.run", "^TestStartDetachedHelper$"},
		Env:        append(os.Environ(), "KIT_DAEMON_TEST_MARKER="+marker),
		Stdin:      input,
	})
	require.NoError(t, err)

	deadline := time.Now().Add(10 * time.Second)
	for {
		if got, err := os.ReadFile(marker); err == nil && string(got) == "from stdin" {
			return
		}
		require.True(t, time.Now().Before(deadline), "detached child never copied its stdin to the marker file")
		time.Sleep(25 * time.Millisecond) //nolint:kennlint // sleeptest: polls a marker written by a detached child process
	}
}
