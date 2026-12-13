package secretref

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"
)

func TestWriteErrorPublished(t *testing.T) {
	err := writeError("key", fmt.Errorf("staging path: %w", atomicfile.ErrNotDurable))
	require.ErrorIs(t, err, atomicfile.ErrNotDurable)
	require.ErrorIs(t, err, atomicfile.ErrPublished)
	require.NotErrorIs(t, err, atomicfile.ErrStagingLeft)
	var source *SourceError
	require.ErrorAs(t, err, &source)
	assert.NotContains(t, err.Error(), "staging path")
}

func TestWriteErrorPreservesPublishedAndStagingLeft(t *testing.T) {
	for _, marker := range []error{atomicfile.ErrPublished, atomicfile.ErrNotDurable} {
		t.Run(marker.Error(), func(t *testing.T) {
			cause := errors.New("secret staging path")
			err := writeError("private-path", errors.Join(marker, atomicfile.ErrStagingLeft, cause))
			require.NotErrorIs(t, err, cause)
			require.ErrorIs(t, err, marker)
			require.ErrorIs(t, err, atomicfile.ErrPublished)
			require.ErrorIs(t, err, atomicfile.ErrStagingLeft)
			var source *SourceError
			require.ErrorAs(t, err, &source)
			assert.NotContains(t, err.Error(), "secret staging path")
			assert.NotContains(t, err.Error(), "private-path")
		})
	}
}

func TestEnsureFileDoesNotReadWinnerWhenStagingRemains(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Chmod(dir, 0o700))
	path := filepath.Join(dir, "token")
	original := writeNew
	writeNew = func(path string, _ []byte, _ ...atomicfile.Option) error {
		require.NoError(t, os.WriteFile(path, []byte("winner"), 0o600))
		return errors.Join(fs.ErrExist, atomicfile.ErrStagingLeft)
	}
	t.Cleanup(func() { writeNew = original })
	got, err := EnsureFile(path, func() (string, error) { return "loser", nil })
	require.ErrorIs(t, err, atomicfile.ErrStagingLeft)
	assert.Empty(t, got.Value)
}
