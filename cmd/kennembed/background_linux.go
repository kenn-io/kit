package main

import (
	"errors"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// background moves every thread to SCHED_IDLE. Linux schedules each thread
// separately, and new threads inherit their creator's policy, so it rescans
// until a pass finds nothing left to change.
func background() error {
	for {
		tasks, err := os.ReadDir("/proc/self/task")
		if err != nil {
			return err
		}
		changed := false
		for _, task := range tasks {
			tid, err := strconv.Atoi(task.Name())
			if err != nil {
				return err
			}
			lowered, err := lowerThread(tid)
			if err != nil {
				return err
			}
			changed = changed || lowered
		}
		if !changed {
			return nil
		}
	}
}

// lowerThread reports whether it changed the thread. A thread that already
// idles or exited since the scan is skipped.
func lowerThread(tid int) (bool, error) {
	attr, err := unix.SchedGetAttr(tid, 0)
	if err != nil || attr.Policy == unix.SCHED_IDLE {
		return false, skipGone(err)
	}
	err = unix.SchedSetAttr(tid, &unix.SchedAttr{Policy: unix.SCHED_IDLE, Nice: attr.Nice}, 0)
	return err == nil, skipGone(err)
}

func skipGone(err error) error {
	if errors.Is(err, unix.ESRCH) {
		return nil
	}
	return err
}
