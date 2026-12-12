package main

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func assertNotBackground(t *testing.T) {
	t.Helper()

	class, err := windows.GetPriorityClass(windows.CurrentProcess())
	require.NoError(t, err)
	assert.NotEqual(t, uint32(windows.IDLE_PRIORITY_CLASS), class)
}

func assertBackground(t *testing.T) {
	t.Helper()

	class, err := windows.GetPriorityClass(windows.CurrentProcess())
	require.NoError(t, err)
	assert.Equal(t, uint32(windows.IDLE_PRIORITY_CLASS), class)
}
