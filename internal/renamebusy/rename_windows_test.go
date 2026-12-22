package renamebusy

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestReplaceStopsBeforeDelayExceedsBudget(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "source")
	dst := filepath.Join(dir, "destination")
	require.NoError(t, os.WriteFile(src, []byte("original"), 0o600))
	handle, err := os.Open(src)
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		closed := make(chan error, 1)
		timer := time.AfterFunc(100*time.Millisecond, func() { closed <- handle.Close() })
		started := time.Now()
		err = Replace(src, dst, 20*time.Millisecond)
		elapsed := time.Since(started)
		if timer.Stop() {
			require.NoError(t, handle.Close())
		} else {
			require.NoError(t, <-closed)
		}
		require.ErrorIs(t, err, windows.ERROR_SHARING_VIOLATION)
		assert.LessOrEqual(t, elapsed, 20*time.Millisecond)
	})
}

func TestReplaceDirWithOpenChild(t *testing.T) {
	const timeout = 10 * time.Second
	tests := []struct {
		name       string
		closeAfter time.Duration
		cancel     bool
		wantErrs   []error
	}{
		{name: "closed before the timeout", closeAfter: 5 * time.Second},
		{name: "held past the timeout", wantErrs: []error{windows.ERROR_ACCESS_DENIED}},
		{name: "canceled while held", cancel: true, wantErrs: []error{context.Canceled, windows.ERROR_ACCESS_DENIED}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "source")
			dst := filepath.Join(dir, "destination")
			require.NoError(t, os.Mkdir(src, 0o700))
			child := filepath.Join(src, "child")
			require.NoError(t, os.WriteFile(child, []byte("original"), 0o600))
			path, err := windows.UTF16PtrFromString(child)
			require.NoError(t, err)
			// Share everything, as a scanner does; the directory is still blocked.
			handle, err := windows.CreateFile(path, windows.GENERIC_READ,
				windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
				windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
			require.NoError(t, err)

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.cancel {
					time.AfterFunc(time.Second, cancel)
				}
				closed := make(chan error, 1)
				closeHandle := func() { closed <- windows.CloseHandle(handle) }
				if tt.closeAfter > 0 {
					time.AfterFunc(tt.closeAfter, closeHandle)
				}
				err = ReplaceDir(ctx, src, dst, timeout)
				if tt.closeAfter == 0 {
					closeHandle()
				}
				require.NoError(t, <-closed)
			})

			if len(tt.wantErrs) == 0 {
				require.NoError(t, err)
				contents, err := os.ReadFile(filepath.Join(dst, "child"))
				require.NoError(t, err)
				assert.Equal(t, "original", string(contents))
				return
			}
			for _, want := range tt.wantErrs {
				require.ErrorIs(t, err, want)
			}
			assert.FileExists(t, child)
			assert.NoDirExists(t, dst)
		})
	}
}
