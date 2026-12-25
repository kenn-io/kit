package processtree

import (
	"os/exec"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

func TestTreeTerminateWithGraceBeforeStart(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "unused")
	tree, err := New(cmd)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tree.Close()) })
	require.NoError(t, tree.TerminateWithGrace(time.Millisecond))
}

func TestTerminateWithGraceKillsOnlyWhatIgnoresTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name      string
		exitAfter time.Duration
		killed    bool
	}{
		{"exits in time", time.Second, false},
		{"ignores the request", time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var calls []string
				err := terminateWithGrace(
					func() error { calls = append(calls, "terminate"); return nil },
					func() bool { return time.Since(start) < tc.exitAfter },
					func() error { calls = append(calls, "kill"); return nil },
					2*time.Second,
				)
				require.NoError(t, err)
				if tc.killed {
					require.Equal(t, []string{"terminate", "kill"}, calls)
					require.Equal(t, 2*time.Second, time.Since(start))
				} else {
					require.Equal(t, []string{"terminate"}, calls)
					require.Equal(t, time.Second, time.Since(start))
				}
			})
		})
	}
}
