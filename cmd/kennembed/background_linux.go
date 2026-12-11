package main

import (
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
			attr, err := unix.SchedGetAttr(tid, 0)
			if err != nil {
				return err
			}
			if attr.Policy == unix.SCHED_IDLE {
				continue
			}
			if err := unix.SchedSetAttr(tid, &unix.SchedAttr{Policy: unix.SCHED_IDLE, Nice: attr.Nice}, 0); err != nil {
				return err
			}
			changed = true
		}
		if !changed {
			return nil
		}
	}
}
