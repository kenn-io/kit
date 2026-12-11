package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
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
	cmd.Env = append(os.Environ(), "KIT_KENNEMBED_BACKGROUND_HELPER=1")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
	require.Contains(t, string(output), servedMarker, "serve callback never ran")
}
