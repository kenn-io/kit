package main

import "golang.org/x/sys/unix"

// background moves the whole process into the macOS background band.
func background() error {
	return unix.Setpriority(unix.PRIO_DARWIN_PROCESS, 0, unix.PRIO_DARWIN_BG)
}
