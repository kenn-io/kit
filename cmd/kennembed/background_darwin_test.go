package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func assertNotBackground(t *testing.T) {
	t.Helper()

	background, err := unix.Getpriority(unix.PRIO_DARWIN_PROCESS, 0)
	require.NoError(t, err)
	assert.Equal(t, 0, background)
}

func assertBackground(t *testing.T) {
	t.Helper()

	// XNU reports 1 for a process in the background band.
	background, err := unix.Getpriority(unix.PRIO_DARWIN_PROCESS, 0)
	require.NoError(t, err)
	assert.Equal(t, 1, background)
}
