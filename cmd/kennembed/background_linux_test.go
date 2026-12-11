package main

import (
	"os"
	"runtime"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func assertBackground(t *testing.T) {
	t.Helper()

	// Hold several locked threads so the check covers ones started afterward.
	var started sync.WaitGroup
	release := make(chan struct{})
	defer close(release)
	for range 4 {
		started.Add(1)
		go func() {
			runtime.LockOSThread()
			started.Done()
			<-release
		}()
	}
	started.Wait()

	tasks, err := os.ReadDir("/proc/self/task")
	require.NoError(t, err)
	require.Greater(t, len(tasks), 4)
	for _, task := range tasks {
		tid, err := strconv.Atoi(task.Name())
		require.NoError(t, err)
		attr, err := unix.SchedGetAttr(tid, 0)
		require.NoError(t, err)
		assert.Equal(t, uint32(unix.SCHED_IDLE), attr.Policy, "thread %d", tid)
	}
}
