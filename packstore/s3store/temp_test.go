package s3store

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/safefileio"
)

func TestCreatePrivateTempCreatesValidatedPrivateFile(t *testing.T) {
	require := require.New(t)
	file, err := createPrivateTemp("stage-*")
	require.NoError(err)
	t.Cleanup(func() {
		require.NoError(file.Close())
		require.NoError(os.Remove(file.Name()))
	})

	require.NoError(safefileio.ValidatePrivateCurrentUserFile(file))
	//nolint:usetesting // verifies staging directly in os.TempDir rather than a predictable subdirectory
	assert.Equal(t, filepath.Clean(os.TempDir()), filepath.Clean(filepath.Dir(file.Name())))
}
