package processtree

import "golang.org/x/sys/unix"

// Process states from <sys/proc.h>, which x/sys/unix does not define.
const (
	zombieState = 5      // SZOMB
	exitingFlag = 0x2000 // P_WEXIT
)

// groupExited reports whether no process in the group is still running. macOS
// refuses with EPERM, not ESRCH, to signal a group that holds only processes
// that are exiting or have not been collected.
func groupExited(pgid int) bool {
	members, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false
	}
	for _, member := range members {
		if member.Proc.P_stat != zombieState && member.Proc.P_flag&exitingFlag == 0 {
			return false
		}
	}
	return true
}
