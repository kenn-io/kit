package main

import (
	"errors"
	"fmt"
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
			if errors.Is(err, unix.ESRCH) {
				continue // the thread exited
			}
			if err != nil {
				return fmt.Errorf("read thread %d scheduling: %w", tid, err)
			}
			if attr.Policy == unix.SCHED_IDLE {
				continue
			}
			err = unix.SchedSetAttr(tid, &unix.SchedAttr{Policy: unix.SCHED_IDLE, Nice: attr.Nice}, 0)
			if errors.Is(err, unix.ESRCH) {
				continue
			}
			if err != nil {
				return fmt.Errorf("set thread %d to SCHED_IDLE: %w", tid, err)
			}
			changed = true
		}
		if !changed {
			return nil
		}
	}
}
