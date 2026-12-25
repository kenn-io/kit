//go:build !windows

package processtree

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewKeepsTheCallersProcessAttributes(t *testing.T) {
	for _, tc := range []struct {
		name string
		attr syscall.SysProcAttr
		want syscall.SysProcAttr
		runs bool
	}{
		{
			name: "other attributes",
			attr: syscall.SysProcAttr{Noctty: true},
			want: syscall.SysProcAttr{Noctty: true, Setpgid: true},
		},
		{
			name: "a preset process group",
			attr: syscall.SysProcAttr{Pgid: syscall.Getpgrp()},
			want: syscall.SysProcAttr{Setpgid: true},
		},
		{
			name: "its own session",
			attr: syscall.SysProcAttr{Setsid: true},
			want: syscall.SysProcAttr{Setsid: true},
			runs: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "true")
			cmd.SysProcAttr = &tc.attr
			tree, err := New(cmd)
			require.NoError(t, err)

			assert.Equal(t, tc.want, *cmd.SysProcAttr)
			if tc.runs {
				require.NoError(t, tree.Start())
				require.NoError(t, tree.Wait())
			}
			require.NoError(t, tree.Close())
		})
	}
}

func TestCancelReportsAnExitedProcessAsDone(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "true")
	tree, err := New(cmd)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tree.Close()) })
	require.NoError(t, cmd.Start())
	require.NoError(t, cmd.Wait())

	require.ErrorIs(t, tree.Cancel(time.Millisecond), os.ErrProcessDone)
	require.NoError(t, tree.TerminateWithGrace(time.Millisecond))
}
