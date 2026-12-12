package main

import "golang.org/x/sys/windows"

// background moves the whole process into the idle priority class.
func background() error {
	return windows.SetPriorityClass(windows.CurrentProcess(), windows.IDLE_PRIORITY_CLASS)
}
