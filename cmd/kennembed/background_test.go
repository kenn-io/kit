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

// The child lowers its priority, then takes its core count from the cpu-cores
// file in the shared embeddings directory, whatever -data-dir says, never above
// the machine's CPUs. Raising GOMAXPROCS must leave the priority lowered.
func TestBackgroundAndCores(t *testing.T) {
	if os.Getenv("KIT_KENNEMBED_CHILD") != "" {
		start([]string{"-data-dir", os.Getenv("KIT_KENNEMBED_CORES_DIR")}, func(context.Context, embedserver.Options) error {
			assertBackground(t)
			fmt.Print(runtime.GOMAXPROCS(0))
			return nil
		})
		return
	}
	run := func(t *testing.T, contents *string) (stdout, stderr string) {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		if contents != nil {
			shared, err := embedlocal.DefaultDir()
			require.NoError(t, err)
			require.NoError(t, os.MkdirAll(shared, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(shared, "cpu-cores"), []byte(*contents), 0o600))
		}
		var errOut strings.Builder
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBackgroundAndCores$")
		cmd.Env = append(os.Environ(), "KIT_KENNEMBED_CHILD=1", "KIT_KENNEMBED_CORES_DIR="+t.TempDir(), "HOME="+home, "USERPROFILE="+home)
		cmd.Stderr = &errOut
		output, err := cmd.Output()
		require.NoError(t, err, "%s", errOut.String())
		return string(output), errOut.String()
	}
	two, huge, bad := "2", "100000000", "bad"
	for name, tc := range map[string]struct {
		contents *string
		want     int
		stderr   string
	}{
		"no file": {nil, 1, ""},
		"two":     {&two, min(2, runtime.NumCPU()), ""},
		"huge":    {&huge, runtime.NumCPU(), ""},
		"bad":     {&bad, 1, "kennembed: cpu-cores must hold a positive whole number"},
	} {
		t.Run(name, func(t *testing.T) {
			stdout, stderr := run(t, tc.contents)
			require.True(t, strings.HasPrefix(stdout, strconv.Itoa(tc.want)+"PASS"), "got %q, want %d", stdout, tc.want)
			if tc.stderr != "" {
				assert.Contains(t, stderr, tc.stderr)
			}
		})
	}
}
