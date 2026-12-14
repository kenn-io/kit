package daemon

import (
	"errors"
	"os"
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
			cleanup, err := store.Publish(rec, token)
			require.NoError(err)
			require.NoError(oldCleanup())
			records, err := store.List()
			require.NoError(err)
			require.Len(records, 1)
			if token != "" {
				body, err := os.ReadFile(records[0].Metadata["token_path"])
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
}
