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
	for _, siblings := range children {
		for _, process := range siblings {
			if process.pid == rootPID {
				rootCreated = process.created
			}
		}
	}
	require.NotZero(t, rootCreated)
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

func TestKillChildrenSkipsProcessOlderThanParent(t *testing.T) {
	// Windows gives out multiples of 4 from the low end as process IDs, and none of
	// these creation times can match a live process, so nothing can be killed.
	const (
		root uint32 = 0xfffffff0 - 4*iota
		stale
		current
		staleChild
		currentChild
	)
	children := map[uint32][]windowsProcess{
		// A process from an earlier owner of the root's PID can retain that parent ID.
		root:    {{pid: stale, created: 99}, {pid: current, created: 100}},
		stale:   {{pid: staleChild, created: 101}},
		current: {{pid: currentChild, created: 100}},
	}
	require.NoError(t, killChildren(root, 100, children))
	// The walk removes each process it visits, so only the stale branch remains.
	require.Equal(t, map[uint32][]windowsProcess{
		stale: {{pid: staleChild, created: 101}},
	}, children)
}
