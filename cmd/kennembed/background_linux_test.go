package main

import (
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func assertNotBackground(t *testing.T) {
	t.Helper()

	attr, err := unix.SchedGetAttr(unix.Gettid(), 0)
	require.NoError(t, err)
	assert.NotEqual(t, uint32(unix.SCHED_IDLE), attr.Policy)
}

func assertBackground(t *testing.T) {
	t.Helper()

	tasks, err := os.ReadDir("/proc/self/task")
	require.NoError(t, err)
	for _, task := range tasks {
		tid, err := strconv.Atoi(task.Name())
		require.NoError(t, err)
		attr, err := unix.SchedGetAttr(tid, 0)
		require.NoError(t, err)
		assert.Equal(t, uint32(unix.SCHED_IDLE), attr.Policy, "thread %d", tid)
	}
}

func TestLowerThreadSkipsExitedThread(t *testing.T) {
	lowered, err := lowerThread(1 << 30)
	require.NoError(t, err)
	assert.False(t, lowered)
}
