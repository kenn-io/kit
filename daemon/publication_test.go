package daemon

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"
)

func TestPublicationRollback(t *testing.T) {
	rec := RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}
	original := writeAtomicFile
	writeAtomicFile = func(string, []byte, ...atomicfile.Option) error { return io.ErrShortWrite }
	t.Cleanup(func() { writeAtomicFile = original })

	t.Run("removes token", func(t *testing.T) {
		require := require.New(t)
		store := RuntimeStore{Dir: t.TempDir(), Prefix: "mcp"}
		cleanup, err := store.Publish(rec, "synthetic-token")
		require.Nil(cleanup)
		require.ErrorIs(err, io.ErrShortWrite)
		entries, err := os.ReadDir(store.Dir)
		require.NoError(err)
		require.Empty(entries)
	})

	t.Run("reports token removal failure", func(t *testing.T) {
		require := require.New(t)
		store := RuntimeStore{Dir: t.TempDir()}
		originalRemove := removePublicationPath
		removePublicationPath = func(string) error { return os.ErrPermission }
		t.Cleanup(func() { removePublicationPath = originalRemove })

		cleanup, err := store.Publish(rec, "synthetic-token")
		require.Nil(cleanup)
		require.ErrorIs(err, io.ErrShortWrite)
		require.ErrorIs(err, os.ErrPermission)
	})
}

func TestPublicationReplacementAndRefresh(t *testing.T) {
	for _, token := range []string{"", "synthetic-token"} {
		t.Run(map[bool]string{true: "with token", false: "without token"}[token != ""], func(t *testing.T) {
			require := require.New(t)
			store := RuntimeStore{Dir: t.TempDir(), Prefix: "mcp"}
			rec := RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}
			oldCleanup, err := store.Publish(rec, token)
			require.NoError(err)
			cleanup, err := store.Publish(rec, token, WithTokenPrefix("listener-"))
			require.NoError(err)
			require.NoError(oldCleanup())
			records, err := store.List()
			require.NoError(err)
			require.Len(records, 1)
			if token != "" {
				tokenPath := records[0].Metadata["token_path"]
				require.True(strings.HasPrefix(filepath.Base(tokenPath), "listener-"), tokenPath)
				body, err := os.ReadFile(tokenPath)
				require.NoError(err)
				require.Equal(token, string(body))
			} else {
				require.Empty(records[0].Metadata["token_path"])
			}
			records[0].Metadata["backend_url"] = "http://localhost:4321"
			_, err = store.Write(records[0])
			require.NoError(err)
			require.NoError(cleanup())
			records, err = store.List()
			require.NoError(err)
			require.Empty(records)
			entries, err := os.ReadDir(store.Dir)
			require.NoError(err)
			require.Empty(entries)
		})
	}
}

func TestPublicationInvalidInputDoesNotPrepareDirectory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix string
		rec    RuntimeRecord
		opts   []PublishOption
	}{
		{"address", "mcp", RuntimeRecord{PID: os.Getpid()}, nil},
		{"pid", "mcp", RuntimeRecord{Address: "localhost:1234"}, nil},
		{"prefix", "bad/name", RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}, nil},
		{"token prefix", "mcp", RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}, []PublishOption{WithTokenPrefix("bad/name")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			dir := filepath.Join(t.TempDir(), "missing")
			cleanup, err := (RuntimeStore{Dir: dir, Prefix: tc.prefix}).Publish(tc.rec, "synthetic-token", tc.opts...)
			require.Error(err)
			require.Nil(cleanup)
			_, err = os.Stat(dir)
			require.ErrorIs(err, os.ErrNotExist)
			if runtime.GOOS != "windows" {
				require.NoError(os.Mkdir(dir, 0o755))
				require.NoError(os.Chmod(dir, 0o755))
				_, err = (RuntimeStore{Dir: dir, Prefix: tc.prefix}).Publish(tc.rec, "synthetic-token", tc.opts...)
				require.Error(err)
				info, err := os.Stat(dir)
				require.NoError(err)
				require.Equal(os.FileMode(0o755), info.Mode().Perm())
			}
		})
	}
}

func TestPublicationUnmarkedReplacementKeepsReferencedToken(t *testing.T) {
	require := require.New(t)
	store := RuntimeStore{Dir: t.TempDir()}
	rec := RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}
	cleanup, err := store.Publish(rec, "synthetic-token")
	require.NoError(err)
	records, err := store.List()
	require.NoError(err)
	require.Len(records, 1)
	tokenPath := records[0].Metadata["token_path"]
	delete(records[0].Metadata, publicationIDKey)
	_, err = store.Write(records[0])
	require.NoError(err)
	require.NoError(cleanup())
	records, err = store.List()
	require.NoError(err)
	require.Len(records, 1)
	body, err := os.ReadFile(tokenPath)
	require.NoError(err)
	require.Equal("synthetic-token", string(body))
}

func TestPublicationCleanupRecordFailureKeepsToken(t *testing.T) {
	for _, failure := range []string{"read", "remove"} {
		t.Run(failure, func(t *testing.T) {
			require := require.New(t)
			store := RuntimeStore{Dir: t.TempDir()}
			cleanup, err := store.Publish(RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}, "synthetic-token")
			require.NoError(err)
			records, err := store.List()
			require.NoError(err)
			require.Len(records, 1)
			tokenPath := records[0].Metadata["token_path"]
			if failure == "read" {
				original := openRuntimeFile
				openRuntimeFile = func(string) (*os.File, error) { return nil, os.ErrPermission }
				t.Cleanup(func() { openRuntimeFile = original })
				err = cleanup()
				openRuntimeFile = original
			} else {
				original := removePublicationPath
				removePublicationPath = func(path string) error {
					if path == records[0].SourcePath {
						return os.ErrPermission
					}
					return original(path)
				}
				t.Cleanup(func() { removePublicationPath = original })
				err = cleanup()
				removePublicationPath = original
			}
			require.ErrorIs(err, os.ErrPermission)
			body, err := os.ReadFile(tokenPath)
			require.NoError(err)
			require.Equal("synthetic-token", string(body))
			records, err = store.List()
			require.NoError(err)
			require.Len(records, 1)
			require.NoError(cleanup())
		})
	}
}

func TestPublicationCleanupMissingDirectory(t *testing.T) {
	require := require.New(t)
	dir := filepath.Join(t.TempDir(), "runtime")
	store := RuntimeStore{Dir: dir}
	cleanup, err := store.Publish(RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}, "synthetic-token")
	require.NoError(err)
	records, err := store.List()
	require.NoError(err)
	require.Len(records, 1)
	require.NoError(os.Remove(records[0].SourcePath))
	require.NoError(os.Remove(records[0].Metadata["token_path"]))
	require.NoError(os.Remove(dir))
	require.NoError(cleanup())
	_, err = os.Stat(dir)
	require.ErrorIs(err, os.ErrNotExist)
}

func TestPublicationCleanupDoesNotRemoveReusedTokenPath(t *testing.T) {
	require := require.New(t)
	store := RuntimeStore{Dir: t.TempDir()}
	cleanup, err := store.Publish(RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}, "synthetic-token")
	require.NoError(err)
	records, err := store.List()
	require.NoError(err)
	require.Len(records, 1)
	tokenPath := records[0].Metadata["token_path"]
	require.True(strings.HasPrefix(filepath.Base(tokenPath), "daemon-token-"), tokenPath)
	require.NoError(cleanup())
	require.NoError(os.WriteFile(tokenPath, []byte("replacement-token"), 0o600))
	require.NoError(cleanup())
	body, err := os.ReadFile(tokenPath)
	require.NoError(err)
	require.Equal("replacement-token", string(body))
}

func TestPublicationCleanupRetriesTokenRemoval(t *testing.T) {
	require := require.New(t)
	store := RuntimeStore{Dir: t.TempDir()}
	cleanup, err := store.Publish(RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}, "synthetic-token")
	require.NoError(err)
	records, err := store.List()
	require.NoError(err)
	require.Len(records, 1)
	tokenPath := records[0].Metadata["token_path"]
	original := removePublicationPath
	removePublicationPath = func(path string) error {
		if path == tokenPath {
			return os.ErrPermission
		}
		return original(path)
	}
	t.Cleanup(func() { removePublicationPath = original })
	require.ErrorIs(cleanup(), os.ErrPermission)
	removePublicationPath = original
	require.NoError(cleanup())
	_, err = os.Stat(tokenPath)
	require.ErrorIs(err, os.ErrNotExist)
}

func TestPublicationCleanupAfterUnmarkedReplacement(t *testing.T) {
	require := require.New(t)
	store := RuntimeStore{Dir: t.TempDir()}
	cleanup, err := store.Publish(RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}, "synthetic-token")
	require.NoError(err)
	records, err := store.List()
	require.NoError(err)
	require.Len(records, 1)
	delete(records[0].Metadata, publicationIDKey)
	_, err = store.Write(records[0])
	require.NoError(err)
	require.NoError(cleanup())
	require.NoError(os.Remove(records[0].SourcePath))
	require.NoError(cleanup())
	body, err := os.ReadFile(records[0].Metadata["token_path"])
	require.NoError(err)
	require.Equal("synthetic-token", string(body))
}

func TestCleanupDeadKeepsRecordWhenTokenRemovalFails(t *testing.T) {
	const dead = 999999
	if ProcessAlive(dead) {
		t.Skipf("pid %d is alive on this host", dead)
	}
	require := require.New(t)
	store := RuntimeStore{Dir: t.TempDir(), Prefix: "tool"}
	_, err := store.Publish(RuntimeRecord{PID: dead, Address: "127.0.0.1:1234"}, "synthetic-token")
	require.NoError(err)
	records, err := store.List()
	require.NoError(err)
	require.Len(records, 1)
	tokenPath := records[0].Metadata["token_path"]

	original := removePublicationPath
	removePublicationPath = func(path string) error {
		if path == tokenPath {
			return os.ErrPermission
		}
		return original(path)
	}
	t.Cleanup(func() { removePublicationPath = original })

	removed, err := store.CleanupDead()
	require.NoError(err)
	require.Zero(removed)
	require.FileExists(records[0].SourcePath)
	require.FileExists(tokenPath)

	removePublicationPath = original
	removed, err = store.CleanupDead()
	require.NoError(err)
	require.Equal(1, removed)
	require.NoFileExists(records[0].SourcePath)
	require.NoFileExists(tokenPath)
}
