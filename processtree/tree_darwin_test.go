package processtree

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAGroupOfExitedProcessesIsDone(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "true")
	tree, err := New(cmd)
	require.NoError(t, err)
	require.NoError(t, tree.Start())
	// macOS refuses the group once every process in it has exited.
	require.Eventually(t, func() bool {
		return errors.Is(syscall.Kill(-cmd.Process.Pid, 0), syscall.EPERM)
	}, testTimeout, time.Millisecond)

	require.ErrorIs(t, tree.cancel(time.Millisecond), os.ErrProcessDone)
	require.NoError(t, tree.Close())
	require.NoError(t, tree.Wait())
}

func TestARunningProcessKeepsItsGroupFromBeingDone(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "sleep", "60")
	tree, err := New(cmd)
	require.NoError(t, err)
	require.NoError(t, tree.Start())
	t.Cleanup(func() {
		assert.NoError(t, tree.Close())
		assert.Error(t, tree.Wait(), "the program was killed")
	})

	assert.False(t, groupExited(cmd.Process.Pid))
}
