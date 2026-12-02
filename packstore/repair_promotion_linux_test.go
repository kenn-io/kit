package packstore

import (
	"bytes"
	"os"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// A process killed between creating a `.staging-` name and moving the verified
// copy onto it leaves an empty recovery file and the good bytes under `.write-`,
// where sweeps remove them. Promotion must therefore be the single move.
func TestRepairPromotionCreatesNoStagingFileBeforeMove(t *testing.T) {
	content := []byte("verified repair promoted in one move")
	hash := hashForTest(content)
	for _, api := range []string{"loose", "backend"} {
		t.Run(api, func(t *testing.T) {
			layout := layoutForStoreTest(t)
			stagingDir := layout.LooseStagingDir(hash)
			require.NoError(t, os.MkdirAll(stagingDir, 0o700))
			fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
			require.NoError(t, err)
			defer func() { assert.NoError(t, unix.Close(fd)) }()
			_, err = unix.InotifyAddWatch(fd, stagingDir, unix.IN_CREATE|unix.IN_MOVED_TO)
			require.NoError(t, err)

			if api == "loose" {
				store, err := NewLooseStore(layout)
				require.NoError(t, err)
				_, err = store.Repair(t.Context(), bytes.NewReader(content), LooseIdentity{Hash: hash, Size: int64(len(content))}, RepairOptions{Durability: DurablePublication})
				require.NoError(t, err)
			} else {
				backend, err := NewFilesystemBackend(layout, FilesystemBackendOptions{})
				require.NoError(t, err)
				require.NoError(t, backend.ReplaceOwnership(t.Context(), Ownership{Format: OwnershipFormatV1, Vault: "test-vault", Store: "test-store", Epoch: "epoch-1"}, nil))
				_, err = backend.RepairLoose(t.Context(), hash, bytes.NewReader(content), PublishOptions{Durability: DurablePublication, ExpectedSize: int64(len(content)), SizeKnown: true})
				require.NoError(t, err)
			}
			assert.Equal(t, content, mustReadFile(t, layout.LoosePath(hash)))

			var created, moved []string
			buf := make([]byte, 64<<10)
			n, err := unix.Read(fd, buf)
			require.NoError(t, err)
			for off := 0; off < n; {
				event := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
				nameBytes := buf[off+unix.SizeofInotifyEvent : off+unix.SizeofInotifyEvent+int(event.Len)]
				name := string(bytes.TrimRight(nameBytes, "\x00"))
				if strings.HasPrefix(name, looseStagingPrefix) {
					if event.Mask&unix.IN_CREATE != 0 {
						created = append(created, name)
					}
					if event.Mask&unix.IN_MOVED_TO != 0 {
						moved = append(moved, name)
					}
				}
				off += unix.SizeofInotifyEvent + int(event.Len)
			}
			assert.Empty(t, created, "promotion created a recovery name before moving the verified copy")
			assert.Len(t, moved, 1)
		})
	}
}
