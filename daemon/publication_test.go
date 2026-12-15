package daemon

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"
)

func TestPublicationRollback(t *testing.T) {
	for _, published := range []bool{false, true} {
		t.Run(map[bool]string{false: "before write", true: "after write"}[published], func(t *testing.T) {
			require := require.New(t)
			store := RuntimeStore{Dir: t.TempDir(), Prefix: "mcp"}
			rec := RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}
			original := writeAtomicFile
			writeAtomicFile = func(path string, data []byte, opts ...atomicfile.Option) error {
				if published {
					if err := original(path, data, opts...); err != nil {
						return err
					}
					return atomicfile.ErrNotDurable
				}
				return os.ErrPermission
			}
			t.Cleanup(func() { writeAtomicFile = original })
			cleanup, err := store.Publish(rec, "synthetic-token")
			require.Nil(cleanup)
			if published {
				require.ErrorIs(err, atomicfile.ErrNotDurable)
			} else {
				require.ErrorIs(err, os.ErrPermission)
			}
			entries, err := os.ReadDir(store.Dir)
			require.NoError(err)
			require.Empty(entries)
			records, err := store.List()
			require.NoError(err)
			require.Empty(records)
		})
	}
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

func TestPublicationRollbackReportsCleanupError(t *testing.T) {
	require := require.New(t)
	store := RuntimeStore{Dir: t.TempDir()}
	original := writeAtomicFile
	writeAtomicFile = func(path string, _ []byte, _ ...atomicfile.Option) error {
		require.NoError(os.Mkdir(path, 0o700))
		require.NoError(os.WriteFile(path+"/block", []byte("fixture"), 0o600))
		return errors.Join(atomicfile.ErrNotDurable, os.ErrPermission)
	}
	t.Cleanup(func() { writeAtomicFile = original })
	cleanup, err := store.Publish(RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}, "synthetic-token")
	require.Nil(cleanup)
	require.ErrorIs(err, os.ErrPermission)
	require.ErrorContains(err, "publication record")
	entries, err := os.ReadDir(store.Dir)
	require.NoError(err)
	require.Len(entries, 2)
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

func TestPublicationRollbackRemovalFailureKeepsToken(t *testing.T) {
	require := require.New(t)
	store := RuntimeStore{Dir: t.TempDir()}
	originalWrite := writeAtomicFile
	originalRemove := removePublicationPath
	var recordPath string
	writeAtomicFile = func(path string, data []byte, opts ...atomicfile.Option) error {
		recordPath = path
		if err := originalWrite(path, data, opts...); err != nil {
			return err
		}
		return atomicfile.ErrNotDurable
	}
	removePublicationPath = func(path string) error {
		if path == recordPath {
			return os.ErrPermission
		}
		return originalRemove(path)
	}
	t.Cleanup(func() {
		writeAtomicFile = originalWrite
		removePublicationPath = originalRemove
	})
	cleanup, err := store.Publish(RuntimeRecord{PID: os.Getpid(), Address: "localhost:1234"}, "synthetic-token")
	require.Nil(cleanup)
	require.ErrorIs(err, atomicfile.ErrNotDurable)
	require.ErrorIs(err, os.ErrPermission)
	records, err := store.List()
	require.NoError(err)
	require.Len(records, 1)
	body, err := os.ReadFile(records[0].Metadata["token_path"])
	require.NoError(err)
	require.Equal("synthetic-token", string(body))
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
