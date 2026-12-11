package daemon

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiscoverUnreadableRecord(t *testing.T) {
	for _, validate := range []bool{false, true} {
		t.Run(strconv.FormatBool(validate), func(t *testing.T) {
			store := RuntimeStore{Dir: t.TempDir(), ValidateFiles: validate}
			path, err := store.Write(NewRuntimeRecord("tool", "v1", Endpoint{Address: "localhost:1"}))
			require.NoError(t, err)
			original := openRuntimeFile
			openRuntimeFile = func(name string) (*os.File, error) {
				if name == path {
					return nil, errors.New("open fault")
				}
				return original(name)
			}
			t.Cleanup(func() { openRuntimeFile = original })
			_, _, found, err := Discover(t.Context(), store, DiscoverOptions{})
			require.ErrorIs(t, err, ErrRuntimeRecordDamaged)
			assert.False(t, found)
		})
	}
}

func TestDiscoverDamagedFilenameAlias(t *testing.T) {
	server := httptest.NewServer(NewPingHandler(PingHandlerOptions{}))
	t.Cleanup(server.Close)
	store := RuntimeStore{Dir: t.TempDir()}
	pid := os.Getpid()
	_, err := store.Write(NewRuntimeRecord("tool", "v1", Endpoint{Address: strings.TrimPrefix(server.URL, "http://")}))
	require.NoError(t, err)
	alias := filepath.Join(store.Dir, fmt.Sprintf("daemon.0%d.json", pid))
	require.NoError(t, os.WriteFile(alias, []byte("{broken"), 0o600))
	_, _, found, err := Discover(t.Context(), store, DiscoverOptions{Accept: func(RuntimeRecord, PingInfo) bool { return false }})
	require.ErrorIs(t, err, ErrRuntimeRecordDamaged)
	assert.False(t, found)
}
