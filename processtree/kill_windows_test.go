//go:build windows

package processtree

import (
	"net"
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

// grandparentRole starts a program that starts a helper, and exits nonzero once
// that program fails.
const grandparentRole = "grandparent"

func init() {
	helperRoles[grandparentRole] = func(net.Conn) {
		// The child outlives this function, so it takes no context.
		child := exec.Command(os.Args[0]) //nolint:noctx // fixed current test executable.
		child.Env = append(os.Environ(), roleEnv+"="+programRole)
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		go func() {
			if child.Wait() != nil {
				os.Exit(1)
			}
		}()
	}
}

func TestKillOnCancelAfterIntermediateExit(t *testing.T) {
	h := newHelpers(t)
	cmd := command(t.Context(), h, grandparentRole)
	cmd.Stdout = nil // Wait must return while the helper lives.
	KillOnCancel(cmd)
	require.NoError(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Cancel()
			_ = cmd.Wait()
		}
	}()
	peers := h.accept(t, 3)

	children, err := snapshotProcesses()
	require.NoError(t, err)
	rootPID := uint32(cmd.Process.Pid)
	var rootCreated int64
	for _, child := range children[uint32(os.Getpid())] {
		if child.pid == rootPID {
			rootCreated = child.created
		}
	}
	require.NotZero(t, rootCreated)
	// A process from an earlier owner of the root's PID can retain that parent ID.
	children[rootPID] = append(children[rootPID], windowsProcess{pid: uint32(os.Getpid()), created: rootCreated - 1})
	// The root can also have a console host, which has no children.
	var intermediates []windowsProcess
	for _, child := range children[rootPID] {
		if child.created >= rootCreated && len(children[child.pid]) > 0 {
			intermediates = append(intermediates, child)
		}
	}
	require.Len(t, intermediates, 1)
	middle := intermediates[0]
	handle, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, middle.pid)
	require.NoError(t, err)
	defer func() {
		if handle != 0 {
			_ = windows.CloseHandle(handle)
		}
	}()

	// A different creation time must preserve the live process at this PID.
	replacement := middle
	replacement.created++
	require.NoError(t, killChild(replacement))
	state, err := windows.WaitForSingleObject(handle, 1000)
	require.NoError(t, err)
	require.Equal(t, uint32(windows.WAIT_TIMEOUT), state)

	require.NoError(t, windows.TerminateProcess(handle, 1))
	require.Error(t, cmd.Wait())
	require.NoError(t, windows.CloseHandle(handle))
	handle = 0
	peers[helperRole].requireRunning(t)
	require.NoError(t, killChildren(rootPID, rootCreated, children))
	peers[helperRole].requireGone(t)
}
