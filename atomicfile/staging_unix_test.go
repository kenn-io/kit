//go:build unix

package atomicfile

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteNewReportsPublishedStagingFile(t *testing.T) {
	dir := realTempDir(t)
	target := filepath.Join(dir, "target")
	var staging string
	original := removeFile
	removeFile = func(path string) error {
		staging = path
		return errors.New("removal failed")
	}
	t.Cleanup(func() { removeFile = original })

	err := WriteNew(target, []byte("secret"))

	require.ErrorIs(t, err, ErrPublished)
	require.ErrorIs(t, err, ErrStagingLeft)
	require.NotEmpty(t, staging)
	assert.Equal(t, "secret", readFile(t, target))
	assert.Equal(t, "secret", readFile(t, staging))
}
