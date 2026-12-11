package daemon_test

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
)

// TestStartDetachedHelper is not a real test: TestStartDetachedLauncherHelper
// starts it as a detached child. It waits until the test reports that the
// launcher has exited, then copies its stdin into the marker file.
func TestStartDetachedHelper(t *testing.T) {
	marker := os.Getenv("KIT_DAEMON_TEST_MARKER")
	if marker == "" {
		t.Skip("helper process for TestStartDetachedRunsChild")
	}
	release := os.Getenv("KIT_DAEMON_TEST_RELEASE")
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(release); err == nil {
			break
		}
		require.True(t, time.Now().Before(deadline), "launcher exit was never reported")
		time.Sleep(25 * time.Millisecond) //nolint:kennlint // sleeptest: polls a file written by the grandparent test process
	}
	input, err := io.ReadAll(os.Stdin)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(marker, append([]byte("read:"), input...), 0o600))
}

// TestStartDetachedLauncherHelper is not a real test: it is the caller of
// StartDetached, run in its own process so that it can exit before the
// detached child reads its stdin.
func TestStartDetachedLauncherHelper(t *testing.T) {
	source := os.Getenv("KIT_DAEMON_TEST_STDIN")
	if source == "" {
		t.Skip("helper process for TestStartDetachedRunsChild")
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	opts := daemon.StartDetachedOptions{
		Executable: exe,
		Args:       []string{"-test.run", "^TestStartDetachedHelper$"},
	}
	switch source {
	case "file":
		input, err := os.Open(os.Getenv("KIT_DAEMON_TEST_INPUT"))
		require.NoError(t, err)
		defer input.Close()
		opts.Stdin = input
	case "pipe":
		reader, writer, err := os.Pipe()
		require.NoError(t, err)
		defer reader.Close()
		_, err = writer.WriteString("from stdin")
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		opts.Stdin = reader
	}
	require.NoError(t, daemon.StartDetached(t.Context(), opts))
}

func TestStartDetachedRunsChild(t *testing.T) {
	tests := []struct {
		stdin string
		want  string
	}{
		{stdin: "file", want: "read:from stdin"},
		{stdin: "pipe", want: "read:from stdin"},
		{stdin: "nil", want: "read:"},
	}
	for _, tt := range tests {
		t.Run(tt.stdin, func(t *testing.T) {
			exe, err := os.Executable()
			require.NoError(t, err)
			dir := t.TempDir()
			marker := filepath.Join(dir, "marker")
			release := filepath.Join(dir, "release")
			input := filepath.Join(dir, "input")
			require.NoError(t, os.WriteFile(input, []byte("from stdin"), 0o600))

			launcher := exec.CommandContext(t.Context(), exe, "-test.run", "^TestStartDetachedLauncherHelper$")
			launcher.Env = append(os.Environ(),
				"KIT_DAEMON_TEST_STDIN="+tt.stdin,
				"KIT_DAEMON_TEST_INPUT="+input,
				"KIT_DAEMON_TEST_MARKER="+marker,
				"KIT_DAEMON_TEST_RELEASE="+release,
			)
			output, err := launcher.CombinedOutput()
			require.NoError(t, err, "launcher failed: %s", output)
			require.NoError(t, os.WriteFile(release, nil, 0o600))

			deadline := time.Now().Add(10 * time.Second)
			for {
				if got, err := os.ReadFile(marker); err == nil && string(got) == tt.want {
					return
				}
				require.True(t, time.Now().Before(deadline), "detached child never copied its stdin to the marker file")
				time.Sleep(25 * time.Millisecond) //nolint:kennlint // sleeptest: polls a marker written by a detached child process
			}
		})
	}
}
