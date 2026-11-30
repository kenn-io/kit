//go:build windows

package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRuntimeStoreCleanupOpensValidatedRecordsOnce(t *testing.T) {
	store := RuntimeStore{Dir: filepath.Join(t.TempDir(), "runtime"), ValidateFiles: true}
	for _, pid := range []int{os.Getpid(), os.Getpid() + 1000000} {
		_, err := store.Write(RuntimeRecord{PID: pid, Address: "127.0.0.1:123"})
		require.NoError(t, err)
	}
	original := openRuntimeFile
	opens := 0
	openRuntimeFile = func(path string) (*os.File, error) {
		opens++
		return original(path)
	}
	t.Cleanup(func() { openRuntimeFile = original })

	_, err := store.CleanupDead()

	require.NoError(t, err)
	require.Equal(t, 2, opens)
}
