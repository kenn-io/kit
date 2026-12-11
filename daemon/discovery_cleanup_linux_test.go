//go:build linux

package daemon

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCleanupKeepsAddresslessLivePIDWithGoneIdentity(t *testing.T) {
	store := RuntimeStore{Dir: t.TempDir()}
	rec := RuntimeRecord{PID: os.Getpid(), ProcessIdentityV2: "linux-v1:00000000-0000-0000-0000-000000000000:4026531836:1"}
	require.Equal(t, ProcessScopeGone, RuntimeProcessScope(rec))
	path, err := store.Path(rec.PID)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(fmt.Sprintf(`{"pid":%d,"process_identity_v2":%q}`, rec.PID, rec.ProcessIdentityV2)), 0o600))
	removed, err := store.CleanupDead()
	require.NoError(t, err)
	assert.Zero(t, removed)
	assert.FileExists(t, path)
	_, _, found, err := Discover(t.Context(), store, DiscoverOptions{})
	require.ErrorIs(t, err, ErrRuntimeRecordDamaged)
	assert.False(t, found)
}
