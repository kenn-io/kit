//go:build windows

package processtree

import (
	"fmt"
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
		// Report the child we started instead of inferring it from other processes.
		if _, err := fmt.Fprintln(os.Stdout, child.Process.Pid); err != nil {
			os.Exit(2)
		}
		go func() {
			if child.Wait() != nil {
				os.Exit(1)
			}
		}()
	}
}

func TestKillChildrenAfterIntermediateExit(t *testing.T) {
	h := newHelpers(t)
	cmd := command(t.Context(), h, grandparentRole)
	cmd.Stdout = nil // The child does not inherit this pipe, so Wait can return.
	output, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Cancel()
			_ = cmd.Wait()
		}
	}()
	peers := h.accept(t, 3)
	var middlePID uint32
	_, err = fmt.Fscan(output, &middlePID)
	require.NoError(t, err)

	children, err := snapshotProcesses()
	require.NoError(t, err)
	rootPID := uint32(cmd.Process.Pid)
	var rootCreated int64
	var self windowsProcess
	for _, siblings := range children {
		for _, process := range siblings {
			switch process.pid {
			case rootPID:
				rootCreated = process.created
			case uint32(os.Getpid()):
				self = process
			}
		}
	}
	require.NotZero(t, rootCreated)
	require.NotZero(t, self.created)
	// A process from an earlier owner of the root's PID can retain that parent ID.
	// This entry is the test process itself. Keep its real identity, but count the
	// root as strictly newer even when both have the same creation time, or
	// killChildren would stop this test.
	rootCreated = max(rootCreated, self.created+1)
	children[rootPID] = append(children[rootPID], self)
	var middle windowsProcess
	for _, child := range children[rootPID] {
		if child.pid == middlePID {
			middle = child
			break
		}
	}
	require.NotZero(t, middle.created, "the reported child must be in the snapshot")
	handle, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, middle.pid)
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
	peers[programRole].requireRunning(t)

	require.NoError(t, windows.TerminateProcess(handle, 1))
	require.Error(t, cmd.Wait())
	require.NoError(t, windows.CloseHandle(handle))
	handle = 0
	peers[helperRole].requireRunning(t)
	require.NoError(t, killChildren(rootPID, rootCreated, children))
	peers[helperRole].requireGone(t)
}
