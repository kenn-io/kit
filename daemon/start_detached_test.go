package daemon_test

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
)

// TestStartDetachedHelper is not a real test: TestStartDetachedLauncherHelper
// starts it as a detached child, which copies its stdin into the marker file.
func TestStartDetachedHelper(t *testing.T) {
	marker := os.Getenv("KIT_DAEMON_TEST_MARKER")
	if marker == "" {
		t.Skip("helper process for TestStartDetachedRunsChild")
	}
	input, err := io.ReadAll(os.Stdin)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(marker, input, 0o600))
}

// TestStartDetachedLauncherHelper is not a real test: it is the caller of
// StartDetached, run in its own process so that it can exit before the
// detached child reads its stdin.
func TestStartDetachedLauncherHelper(t *testing.T) {
	if os.Getenv("KIT_DAEMON_TEST_MARKER") == "" {
		t.Skip("helper process for TestStartDetachedRunsChild")
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, daemon.StartDetached(t.Context(), daemon.StartDetachedOptions{
		Executable: exe,
		Args:       []string{"-test.run", "^TestStartDetachedHelper$"},
		Stdin:      os.Stdin,
	}))
}

func TestStartDetachedRunsChild(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	marker := filepath.Join(t.TempDir(), "marker")
	reader, writer, err := os.Pipe()
	require.NoError(t, err)
	defer reader.Close()
	defer writer.Close()

	launcher := exec.CommandContext(t.Context(), exe, "-test.run", "^TestStartDetachedLauncherHelper$")
	launcher.Env = append(os.Environ(), "KIT_DAEMON_TEST_MARKER="+marker)
	launcher.Stdin = reader
	output, err := launcher.CombinedOutput()
	require.NoError(t, err, "launcher failed: %s", output)
	// Input written only now reaches the child after its launcher has exited.
	_, err = writer.WriteString("from stdin")
	require.NoError(t, err)
	require.NoError(t, writer.Close())

	require.Eventually(t, func() bool {
		got, err := os.ReadFile(marker)
		return err == nil && string(got) == "from stdin"
	}, 10*time.Second, 25*time.Millisecond, "detached child never copied its stdin to the marker file")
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

// TestStartDetachedWorkingDirHelper is not a real test:
// TestStartDetachedWorkingDir starts it as a detached child to observe os.Getwd.
func TestStartDetachedWorkingDirHelper(t *testing.T) {
	marker := os.Getenv("KIT_DAEMON_TEST_CWD_MARKER")
	if marker == "" {
		t.Skip("helper process for TestStartDetachedWorkingDir")
	}
	wd, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(marker, []byte(wd), 0o600))
}

func TestStartDetachedWorkingDir(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)

	callerDir := t.TempDir()
	t.Chdir(callerDir)

	t.Run("empty Dir uses neutral directory", func(t *testing.T) {
		marker := filepath.Join(t.TempDir(), "cwd")
		exited := make(chan error, 1)
		require.NoError(t, daemon.StartDetached(t.Context(), daemon.StartDetachedOptions{
			Executable: exe,
			Args:       []string{"-test.run", "^TestStartDetachedWorkingDirHelper$"},
			Env:        append(os.Environ(), "KIT_DAEMON_TEST_CWD_MARKER="+marker),
			Exited:     func(err error) { exited <- err },
		}))
		require.NoError(t, <-exited)
		got, err := os.ReadFile(marker)
		require.NoError(t, err)
		gotPath := string(got)
		callerResolved, err := filepath.EvalSymlinks(callerDir)
		require.NoError(t, err)
		require.NotEqual(t, callerDir, gotPath)
		require.NotEqual(t, callerResolved, gotPath)
		if runtime.GOOS != "windows" {
			require.Equal(t, "/", gotPath)
		} else if vol := filepath.VolumeName(os.Getenv("SystemRoot")); vol != "" {
			require.Equal(t, vol+`\`, gotPath)
		}
	})

	t.Run("relative Executable resolves before switching to neutral directory", func(t *testing.T) {
		relExe, err := filepath.Rel(callerDir, exe)
		if err != nil {
			t.Skipf("cannot form relative path to test binary: %v", err)
		}
		marker := filepath.Join(t.TempDir(), "cwd")
		exited := make(chan error, 1)
		require.NoError(t, daemon.StartDetached(t.Context(), daemon.StartDetachedOptions{
			Executable: relExe,
			Args:       []string{"-test.run", "^TestStartDetachedWorkingDirHelper$"},
			Env:        append(os.Environ(), "KIT_DAEMON_TEST_CWD_MARKER="+marker),
			Exited:     func(err error) { exited <- err },
		}))
		require.NoError(t, <-exited)
		got, err := os.ReadFile(marker)
		require.NoError(t, err)
		if runtime.GOOS != "windows" {
			require.Equal(t, "/", string(got))
		}
	})

	t.Run("explicit Dir is honored", func(t *testing.T) {
		explicitDir := t.TempDir()
		marker := filepath.Join(t.TempDir(), "cwd")
		exited := make(chan error, 1)
		require.NoError(t, daemon.StartDetached(t.Context(), daemon.StartDetachedOptions{
			Executable: exe,
			Args:       []string{"-test.run", "^TestStartDetachedWorkingDirHelper$"},
			Dir:        explicitDir,
			Env:        append(os.Environ(), "KIT_DAEMON_TEST_CWD_MARKER="+marker),
			Exited:     func(err error) { exited <- err },
		}))
		require.NoError(t, <-exited)
		got, err := os.ReadFile(marker)
		require.NoError(t, err)
		expected, err := filepath.EvalSymlinks(explicitDir)
		require.NoError(t, err)
		actual, err := filepath.EvalSymlinks(string(got))
		require.NoError(t, err)
		require.Equal(t, expected, actual)
	})
}
