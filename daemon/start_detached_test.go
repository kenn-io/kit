package daemon_test

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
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
	require.Eventually(t, func() bool {
		_, err := os.Stat(release)
		return err == nil
	}, 10*time.Second, 25*time.Millisecond, "launcher exit was never reported")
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
	if source == "pipe" {
		opts.Stdin = os.Stdin
	}
	require.NoError(t, daemon.StartDetached(t.Context(), opts))
}

func TestStartDetachedRunsChild(t *testing.T) {
	tests := []struct {
		stdin string
		want  string
	}{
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

			launcher := exec.CommandContext(t.Context(), exe, "-test.run", "^TestStartDetachedLauncherHelper$")
			launcher.Env = append(os.Environ(),
				"KIT_DAEMON_TEST_STDIN="+tt.stdin,
				"KIT_DAEMON_TEST_MARKER="+marker,
				"KIT_DAEMON_TEST_RELEASE="+release,
			)
			reader, writer, err := os.Pipe()
			require.NoError(t, err)
			defer reader.Close()
			defer writer.Close()
			if tt.stdin == "pipe" {
				launcher.Stdin = reader
			} else {
				// A nil Stdin must not pass the caller's own input to the child.
				launcher.Stdin = strings.NewReader("launcher input")
			}
			output, err := launcher.CombinedOutput()
			require.NoError(t, err, "launcher failed: %s", output)
			// Input written only now reaches the child after its launcher has exited.
			_, err = writer.WriteString("from stdin")
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			require.NoError(t, os.WriteFile(release, nil, 0o600))

			require.Eventually(t, func() bool {
				got, err := os.ReadFile(marker)
				return err == nil && string(got) == tt.want
			}, 10*time.Second, 25*time.Millisecond, "detached child never copied its stdin to the marker file")
		})
	}
}

// A Go child opens the null device over a closed stdin itself, so only a
// non-Go child can tell empty input from closed input.
func TestStartDetachedNilStdinIsOpen(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs /bin/sh")
	}
	marker := filepath.Join(t.TempDir(), "marker")
	require.NoError(t, daemon.StartDetached(t.Context(), daemon.StartDetachedOptions{
		Executable: "/bin/sh",
		Args:       []string{"-c", `exec 3<&0 && printf open > "$1"`, "sh", marker},
	}))
	require.Eventually(t, func() bool {
		got, err := os.ReadFile(marker)
		return err == nil && string(got) == "open"
	}, 10*time.Second, 25*time.Millisecond, "detached child started with its stdin closed")
}
