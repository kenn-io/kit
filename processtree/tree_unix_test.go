//go:build !windows

package processtree

import (
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewKeepsTheCallersProcessAttributes(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "true")
	cmd.SysProcAttr = &syscall.SysProcAttr{Noctty: true}
	tree, err := New(cmd)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, tree.Close()) })

	assert.True(t, cmd.SysProcAttr.Noctty)
	assert.True(t, cmd.SysProcAttr.Setpgid)
}

func TestTreeTerminateWithGraceExitedProcess(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "true")
	tree, err := New(cmd)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tree.Close()) })
	require.NoError(t, tree.Start())
	require.NoError(t, tree.Wait())

	require.NoError(t, tree.TerminateWithGrace(time.Millisecond))
}

func TestExitedProcessSignalsAreSuccessful(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "true")
	tree, err := New(cmd)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, tree.Close()) })
	require.NoError(t, cmd.Start())
	require.NoError(t, cmd.Wait())

	require.NoError(t, tree.platform.terminate(cmd))
	require.NoError(t, tree.platform.kill(cmd))
}
