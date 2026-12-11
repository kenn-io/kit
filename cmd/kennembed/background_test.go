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
	"go.kenn.io/kit/embedserver"
)

const servedMarker = "background-test-served"

// The child process lowers itself so the test runner keeps its own priority.
func TestBackground(t *testing.T) {
	if os.Getenv("KIT_KENNEMBED_BACKGROUND_HELPER") == "1" {
		start(nil, func(context.Context, embedserver.Options) error {
			assert.Equal(t, 1, runtime.GOMAXPROCS(0))
			assertBackground(t)
			fmt.Print(servedMarker)
			return nil
		})
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBackground$")
	cmd.Env = append(os.Environ(), "KIT_KENNEMBED_BACKGROUND_HELPER=1", "HOME="+t.TempDir(), "USERPROFILE="+t.TempDir())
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
	for contents, want := range map[string]int{"2": min(2, runtime.NumCPU()), "100000000": runtime.NumCPU(), "bad": 1} {
		home := t.TempDir()
		shared := filepath.Join(home, ".kenn", "embeddings")
		require.NoError(t, os.MkdirAll(shared, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(shared, "cpu-cores"), []byte(contents), 0o600))
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCoresFromDataDir$")
		cmd.Env = append(os.Environ(), "KIT_KENNEMBED_CORES_CHILD=1", "KIT_KENNEMBED_CORES_DIR="+t.TempDir(), "HOME="+home, "USERPROFILE="+home)
		output, err := cmd.Output()
		require.NoError(t, err, contents)
		require.True(t, strings.HasPrefix(string(output), strconv.Itoa(want)+"PASS"), "%s: got %q, want %d", contents, output, want)
	}
}
