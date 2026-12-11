package embedserver

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestModelsRejectTextAfterClose(t *testing.T) {
	library := filepath.Join(t.TempDir(), "runtime")
	require.NoError(t, os.WriteFile(library, nil, 0o600))
	m, err := openModels(t.TempDir(), library, nil)
	require.NoError(t, err)
	require.NoError(t, m.Close())
	_, err = m.tokenize(t.Context(), "text")
	require.ErrorIs(t, err, errModelsClosed)
	_, err = m.embedBatch(t.Context(), [][]int{{1}})
	require.ErrorIs(t, err, errModelsClosed)
}
