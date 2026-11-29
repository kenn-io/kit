package binaryprobe

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestProbeHelper is not a test of its own. TestRun runs this test executable
// with -test.run selecting this function and a mode after --probe.
func TestProbeHelper(t *testing.T) {
	i := slices.Index(os.Args, "--probe")
	if i < 0 || i+1 >= len(os.Args) {
		return
	}
	switch os.Args[i+1] {
	case "hold":
		// Start a process that inherits this run's output and holds it open
		// after this process exits.
		cmd := exec.CommandContext(t.Context(), os.Args[0], helperArgs("sleep")...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if cmd.Start() != nil {
			os.Exit(2)
		}
	case "sleep":
		time.Sleep(7 * time.Second) //nolint:kennlint // sleeptest: the descendant must hold the pipe beyond WaitDelay
	case "large":
		_, _ = os.Stdout.WriteString(strings.Repeat("x", 17<<10))
	case "ok", "fail":
		_, _ = os.Stdout.WriteString("stdout message\n")
		_, _ = os.Stderr.WriteString("stderr message\n")
		if os.Args[i+1] == "fail" {
			os.Exit(1)
		}
	}
	os.Exit(0)
}

func helperArgs(mode string) []string {
	return []string{"-test.run=^TestProbeHelper$", "--", "--probe", mode}
}

func TestRun(t *testing.T) {
	t.Parallel()
	binary, err := os.Executable()
	require.NoError(t, err)

	t.Run("returns stdout without stderr", func(t *testing.T) {
		t.Parallel()
		stdout, err := Run(t.Context(), binary, helperArgs("ok"))
		require.NoError(t, err)
		assert.Equal(t, "stdout message\n", string(stdout))
	})
	t.Run("failure reports stdout and stderr", func(t *testing.T) {
		t.Parallel()
		for name, run := range map[string]func() error{
			"Run":        func() error { _, err := Run(t.Context(), binary, helperArgs("fail")); return err },
			"RunDiscard": func() error { return RunDiscard(t.Context(), binary, helperArgs("fail")) },
		} {
			err := run()
			require.Error(t, err, name)
			assert.Contains(t, err.Error(), "stdout message", name)
			assert.Contains(t, err.Error(), "stderr message", name)
		}
	})
	t.Run("stdout limit", func(t *testing.T) {
		t.Parallel()
		_, err := Run(t.Context(), binary, helperArgs("large"))
		require.EqualError(t, err, "stdout exceeds 16 KiB limit")
		require.NoError(t, RunDiscard(t.Context(), binary, helperArgs("large")))
	})
	t.Run("descendant holds output", func(t *testing.T) {
		t.Parallel()
		err := RunDiscard(t.Context(), binary, helperArgs("hold"))
		require.ErrorIs(t, err, exec.ErrWaitDelay)
	})
	t.Run("canceled before start", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := RunDiscard(ctx, binary, helperArgs("ok"))
		require.ErrorIs(t, err, context.Canceled)
		assert.Equal(t, context.Canceled.Error(), err.Error())
	})
}

func TestOutputPrefix(t *testing.T) {
	t.Parallel()
	output := &outputPrefix{limit: outputLimit}
	first := "version `GLIBC_9.99' not found\n"
	chunk := bytes.Repeat([]byte("x"), 32<<10)
	n, err := output.Write([]byte(first))
	require.NoError(t, err)
	assert.Equal(t, len(first), n)
	for range 64 {
		n, err = output.Write(chunk)
		require.NoError(t, err)
		assert.Equal(t, len(chunk), n, "a discarded write must still report success so the process keeps running")
	}
	assert.Len(t, output.buf, outputLimit)
	assert.True(t, strings.HasPrefix(output.String(), strings.TrimSpace(first)))
	assert.True(t, strings.HasSuffix(output.String(), "..."))
}
