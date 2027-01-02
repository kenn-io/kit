//go:build windows

package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// windowsDetachedProcess (DETACHED_PROCESS) starts the daemon without a console.
// Hidden consoles expose CONIN$, which can make terminal-probing libraries block
// forever when nothing is present to answer terminal queries.
const windowsDetachedProcess = 0x00000008

func detachChild(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags |= syscall.CREATE_NEW_PROCESS_GROUP | windowsDetachedProcess
}

func defaultDetachedDir() string {
	for _, env := range []string{"SystemRoot", "SystemDrive"} {
		if vol := filepath.VolumeName(os.Getenv(env)); vol != "" {
			return vol + `\`
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return home
	}
	return os.TempDir()
}
