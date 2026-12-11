package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedserver"
)

const servedMarker = "background-test-served"

// The child process lowers itself so the test runner keeps its own priority.
func TestBackground(t *testing.T) {
	if os.Getenv("KIT_KENNEMBED_BACKGROUND_HELPER") == "1" {
		start(nil, func(context.Context, embedserver.Options) error {
			assertBackground(t)
			fmt.Print(servedMarker)
			return nil
		})
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBackground$")
	home := t.TempDir()
	cmd.Env = append(os.Environ(), "KIT_KENNEMBED_BACKGROUND_HELPER=1", "HOME="+home, "USERPROFILE="+home)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.Contains(t, string(output), servedMarker, "serve callback never ran")
}

// The count comes from the cpu-cores file in the shared embeddings directory,
// whatever -data-dir says, and never exceeds the machine's CPUs.
func TestCoresFromDataDir(t *testing.T) {
	if os.Getenv("KIT_KENNEMBED_CORES_CHILD") != "" {
		start([]string{"-data-dir", os.Getenv("KIT_KENNEMBED_CORES_DIR")}, func(context.Context, embedserver.Options) error {
			fmt.Print(runtime.GOMAXPROCS(0))
			return nil
		})
		return
	}
	run := func(t *testing.T, contents string) (stdout, stderr string) {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		shared, err := embedlocal.DefaultDir()
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(shared, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(shared, "cpu-cores"), []byte(contents), 0o600))
		var errOut strings.Builder
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCoresFromDataDir$")
		cmd.Env = append(os.Environ(), "KIT_KENNEMBED_CORES_CHILD=1", "KIT_KENNEMBED_CORES_DIR="+t.TempDir(), "HOME="+home, "USERPROFILE="+home)
		cmd.Stderr = &errOut
		output, err := cmd.Output()
		require.NoError(t, err, contents)
		return string(output), errOut.String()
	}
	// With one CPU every outcome is one core, so these cases need a second.
	for contents, want := range map[string]int{"2": min(2, runtime.NumCPU()), "100000000": runtime.NumCPU()} {
		t.Run(contents, func(t *testing.T) {
			if runtime.NumCPU() < 2 {
				t.Skip("a core count above one needs at least two CPUs")
			}
			stdout, _ := run(t, contents)
			require.True(t, strings.HasPrefix(stdout, strconv.Itoa(want)+"PASS"), "got %q, want %d", stdout, want)
		})
	}
	t.Run("bad", func(t *testing.T) {
		_, stderr := run(t, "bad")
		assert.Contains(t, stderr, "kennembed: cpu-cores must hold a positive whole number")
	})
}
