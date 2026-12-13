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
	var source *SourceError
	require.ErrorAs(t, err, &source)
	assert.NotContains(t, err.Error(), "staging path")
}

func TestWriteErrorStagingLeft(t *testing.T) {
	err := writeError("private-path", errors.Join(atomicfile.ErrStagingLeft, fs.ErrExist))
	require.ErrorIs(t, err, atomicfile.ErrStagingLeft)
	require.NotErrorIs(t, err, fs.ErrExist)
	var source *SourceError
	require.ErrorAs(t, err, &source)
	assert.Contains(t, err.Error(), "temporary secret file")
	assert.NotContains(t, err.Error(), "private-path")
}

func TestWriteErrorPreservesPublishedAndStagingLeft(t *testing.T) {
	for _, marker := range []error{atomicfile.ErrPublished, atomicfile.ErrNotDurable} {
		t.Run(marker.Error(), func(t *testing.T) {
			err := writeError("private-path", errors.Join(marker, atomicfile.ErrStagingLeft, errors.New("secret staging path")))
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
