package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"
)

func TestRuntimeStoreWriteCheckStaysOutsideDiscoveryNamespaces(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	store := RuntimeStore{Dir: t.TempDir(), Prefix: "tool"}
	prefix, err := store.validatePrefix()
	require.NoError(err)
	probe, err := os.CreateTemp(store.Dir, fmt.Sprintf(runtimeWriteCheckPattern, prefix))
	require.NoError(err)
	t.Cleanup(func() {
		_ = probe.Close()
		_ = os.Remove(probe.Name())
	})

	records, err := store.List()
	require.NoError(err)
	assert.Empty(records)
	name := filepath.Base(probe.Name())
	_, isRecord := pidFromName(prefix, name)
	assert.False(isRecord)
	assert.NotEqual(prefix+".lock", name)
	assert.NotEqual(prefix+".listen.lock", name)
}

func TestRuntimeStoreWriteSkipsDirectorySync(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("requires Unix directory permissions and an unprivileged user")
	}
	require := require.New(t)
	store := RuntimeStore{Dir: t.TempDir()}
	// Allow staging and renaming files, but not opening the directory for sync.
	stage := t.TempDir()
	require.NoError(os.Chmod(stage, 0o300))
	t.Cleanup(func() { require.NoError(os.Chmod(stage, 0o700)) })

	original := writeAtomicFile
	writeAtomicFile = func(path string, data []byte, opts ...atomicfile.Option) error {
		return original(path, data, append(opts, atomicfile.WithStagingDir(stage))...)
	}
	t.Cleanup(func() { writeAtomicFile = original })

	_, err := store.Write(RuntimeRecord{PID: os.Getpid(), Address: "127.0.0.1:7474"})
	require.NoError(err)
}
