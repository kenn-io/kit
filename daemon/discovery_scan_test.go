package daemon

import (
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDiscoverUnreadableRecord(t *testing.T) {
	for _, validate := range []bool{false, true} {
		t.Run(fmt.Sprint(validate), func(t *testing.T) {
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

func TestDiscoverRecordAppearingBetweenLists(t *testing.T) {
	server := httptest.NewServer(NewPingHandler(PingHandlerOptions{}))
	t.Cleanup(server.Close)
	for _, tc := range []struct {
		name     string
		validate bool
		pidCheck bool
	}{
		{name: "reachable"},
		{name: "rejected", validate: true},
		{name: "unreachable", pidCheck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := RuntimeStore{Dir: t.TempDir(), ValidateFiles: tc.validate}
			addr := strings.TrimPrefix(server.URL, "http://")
			if tc.name == "unreachable" {
				addr = "127.0.0.1:1"
			}
			path, err := store.Write(NewRuntimeRecord("tool", "v1", Endpoint{Address: addr}))
			require.NoError(t, err)
			original := openRuntimeFile
			calls := 0
			openRuntimeFile = func(name string) (*os.File, error) {
				if name == path {
					calls++
					if calls == 1 {
						return nil, os.ErrNotExist
					}
				}
				return original(name)
			}
			t.Cleanup(func() { openRuntimeFile = original })
			opts := DiscoverOptions{RequirePIDAlive: tc.pidCheck}
			if tc.name == "rejected" {
				opts.Accept = func(RuntimeRecord, PingInfo) bool { return false }
			}
			_, _, found, err := Discover(t.Context(), store, opts)
			assert.NotErrorIs(t, err, ErrRuntimeRecordDamaged)
			if tc.name == "unreachable" {
				require.ErrorIs(t, err, ErrDaemonUnreachable)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.name == "reachable", found)
		})
	}
}

func TestDiscoverRetainsFirstListRecords(t *testing.T) {
	server := httptest.NewServer(NewPingHandler(PingHandlerOptions{}))
	t.Cleanup(server.Close)
	store := RuntimeStore{Dir: t.TempDir(), ValidateFiles: true}
	pathA, err := store.Write(NewRuntimeRecord("tool", "v1", Endpoint{Address: strings.TrimPrefix(server.URL, "http://")}))
	require.NoError(t, err)
	pidB := StartLivePIDHelperForTest(t)
	pathB, err := store.Write(RuntimeRecord{PID: pidB, Address: "127.0.0.1:1"})
	require.NoError(t, err)
	original := openRuntimeFile
	calls := map[string]int{}
	openRuntimeFile = func(name string) (*os.File, error) {
		calls[name]++
		if name == pathB && calls[name] == 1 || name == pathA && calls[name] == 2 {
			return nil, os.ErrNotExist
		}
		return original(name)
	}
	t.Cleanup(func() { openRuntimeFile = original })
	rec, _, found, err := Discover(t.Context(), store, DiscoverOptions{RequirePIDAlive: true})
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, pathA, rec.SourcePath)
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

func TestDiscoverRecordDamagedBetweenLists(t *testing.T) {
	store := RuntimeStore{Dir: t.TempDir()}
	pathA, err := store.Write(NewRuntimeRecord("tool", "v1", Endpoint{Address: "127.0.0.1:1"}))
	require.NoError(t, err)
	pathB, err := store.Path(StartLivePIDHelperForTest(t))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(pathB, []byte("{broken"), 0o600))
	original := openRuntimeFile
	calls := 0
	openRuntimeFile = func(name string) (*os.File, error) {
		if name == pathA {
			calls++
			if calls == 2 {
				if err := os.WriteFile(pathA, []byte("{broken"), 0o600); err != nil {
					return nil, err
				}
				if err := os.Remove(pathB); err != nil {
					return nil, err
				}
			}
		}
		return original(name)
	}
	t.Cleanup(func() { openRuntimeFile = original })
	_, _, found, err := Discover(t.Context(), store, DiscoverOptions{})
	require.ErrorIs(t, err, ErrRuntimeRecordDamaged)
	assert.False(t, found)
}
