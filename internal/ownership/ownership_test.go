package ownership

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecordAndLoad(t *testing.T) {
	assert.NotNil(t, Record(nil, "example", []string{"hash"}))
	path := Path(filepath.Join(t.TempDir(), "config"), ".agentmcp")
	records, err := Load(path, "test")
	require.NoError(t, err)
	encoded := Record(records, "example", []string{"hash"})
	writer := func(path string, data []byte) error { return os.WriteFile(path, data, 0o600) }
	require.NoError(t, Write(path, "test", nil, encoded, writer))
	records, err = Load(path, "test")
	require.NoError(t, err)
	assert.Equal(t, []string{"hash"}, records["example"])
	require.NoError(t, Write(path, "test", encoded, Record(records, "example", nil), writer))
	assert.NoFileExists(t, path)
	require.NoError(t, os.WriteFile(path, []byte(`{"version":2}`), 0o600))
	_, err = Load(path, "test")
	require.ErrorContains(t, err, "unsupported version")
}
