//go:build windows

package processtree

import (
	"errors"
	"fmt"
	"os/exec"
	"unsafe"

	"golang.org/x/sys/windows"
)

// KillOnCancel makes canceling cmd's context kill the program and what it
// started. Call it before cmd.Start, on a cmd from [exec.CommandContext]. What
// the program leaves after exiting by itself keeps running. A helper whose
// parent exited before the cancel can be missed; [Run] has no such gap. It does
// nothing to a command that has started a process.
func KillOnCancel(cmd *exec.Cmd) {
	if cmd.Process != nil {
		return
	}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Stop descendants before the program. Starting taskkill here can exhaust
		// its cancellation budget on a busy host and leave helpers running.
		err := killDescendants(uint32(cmd.Process.Pid))
		return errors.Join(err, cmd.Process.Kill())
	}
}

type windowsProcess struct {
	pid     uint32
	created int64
}

func killDescendants(pid uint32) error {
	root, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return fmt.Errorf("open process: %w", err)
	}
	defer func() { _ = windows.CloseHandle(root) }()
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(root, &created, &exited, &kernel, &user); err != nil {
		return fmt.Errorf("read process creation time: %w", err)
	}
	children, err := snapshotProcesses()
	if err != nil {
		return err
	}
	return killChildren(pid, int64(uint64(created.HighDateTime)<<32|uint64(created.LowDateTime)), children)
}

func snapshotProcesses() (map[uint32][]windowsProcess, error) {
	// Unlike Toolhelp, this snapshot includes creation times. Retain those
	// identities even when an intermediate process exits before cancellation.
	buffer := make([]byte, 64<<10)
	for {
		var needed uint32
		err := windows.NtQuerySystemInformation(windows.SystemProcessInformation, unsafe.Pointer(&buffer[0]), uint32(len(buffer)), &needed)
		if errors.Is(err, windows.STATUS_INFO_LENGTH_MISMATCH) {
			buffer = make([]byte, int(needed)+(64<<10))
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("snapshot subprocesses: %w", err)
		}
		break
	}
	children := make(map[uint32][]windowsProcess)
	for offset := uint32(0); ; {
		entry := (*windows.SYSTEM_PROCESS_INFORMATION)(unsafe.Pointer(&buffer[offset]))
		parent := uint32(entry.InheritedFromUniqueProcessID)
		children[parent] = append(children[parent], windowsProcess{pid: uint32(entry.UniqueProcessID), created: entry.CreateTime})
		if entry.NextEntryOffset == 0 {
			return children, nil
		}
		offset += entry.NextEntryOffset
	}
}

func killChildren(parent uint32, parentCreated int64, children map[uint32][]windowsProcess) error {
	descendants := children[parent]
	delete(children, parent)
	var result error
	for _, child := range descendants {
		// Parent IDs can outlive their processes and then be reused by the program.
		if child.created < parentCreated {
			continue
		}
		// Traverse first: an exited intermediate helper can still have live
		// descendants, whose captured identities remain valid.
		result = errors.Join(result, killChildren(child.pid, child.created, children), killChild(child))
	}
	return result
}

func killChild(child windowsProcess) error {
	process, err := windows.OpenProcess(windows.PROCESS_TERMINATE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, child.pid)
	if err != nil {
		if errors.Is(err, windows.ERROR_INVALID_PARAMETER) {
			return nil // The child already exited.
		}
		return fmt.Errorf("open subprocess %d: %w", child.pid, err)
	}
	defer func() { _ = windows.CloseHandle(process) }()
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(process, &created, &exited, &kernel, &user); err != nil {
		return fmt.Errorf("read subprocess %d creation time: %w", child.pid, err)
	}
	// Keep the handle open through termination, and reject a reused PID.
	if int64(uint64(created.HighDateTime)<<32|uint64(created.LowDateTime)) != child.created {
		return nil
	}
	if err := windows.TerminateProcess(process, 1); err != nil {
		state, waitErr := windows.WaitForSingleObject(process, 0)
		if waitErr != nil || state != windows.WAIT_OBJECT_0 {
			return errors.Join(fmt.Errorf("stop subprocess %d: %w", child.pid, err), waitErr)
		}
	}
	return nil
}
