package main

import (
	"context"
	"os"
	"os/exec"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedserver"
)

// The child process lowers itself so the test runner keeps its own priority.
func TestBackground(t *testing.T) {
	if os.Getenv("KIT_KENNEMBED_BACKGROUND_HELPER") == "1" {
		served := false
		code := start(nil, func(context.Context, embedserver.Options) error {
			served = true
			assert.Equal(t, 1, runtime.GOMAXPROCS(0))
			assertBackground(t)
			return nil
		})
		assert.Zero(t, code)
		assert.True(t, served)
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBackground$")
	cmd.Env = append(os.Environ(), "KIT_KENNEMBED_BACKGROUND_HELPER=1")
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", output)
}
