//go:build windows

package daemon

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

func TestRuntimeStoreUsesTokenUserAsOwner(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	require.NoError(t, err)
	store := RuntimeStore{Dir: filepath.Join(t.TempDir(), "runtime")}
	rec := RuntimeRecord{PID: os.Getpid(), Address: "127.0.0.1:123"}
	cleanup, err := store.Publish(rec, "synthetic-token")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cleanup()) })
	records, err := store.List()
	require.NoError(t, err)
	require.Len(t, records, 1)
	record, err := store.Path(rec.PID)
	require.NoError(t, err)

	for _, path := range []string{store.Dir, record, records[0].Metadata["token_path"]} {
		sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
		require.NoError(t, err)
		sid, _, err := sd.Owner()
		require.NoError(t, err)
		require.True(t, user.User.Sid.Equals(sid), "owner of %s: %s", path, sid)
	}
}

func TestRuntimeStoreCleanupOpensValidatedRecordsOnce(t *testing.T) {
	store := RuntimeStore{Dir: filepath.Join(t.TempDir(), "runtime")}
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
