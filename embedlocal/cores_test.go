package embedlocal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/hometest"
)

func TestCores(t *testing.T) {
	dir := t.TempDir()
	got, err := Cores(dir)
	require.NoError(t, err)
	assert.Equal(t, 1, got, "missing file")

	for _, tc := range []struct {
		contents string
		want     int
	}{
		{"3\n", 3},
		{" 2 ", 2},
	} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cpu-cores"), []byte(tc.contents), 0o600))
		got, err = Cores(dir)
		require.NoError(t, err)
		assert.Equal(t, tc.want, got, tc.contents)
	}
	for _, bad := range []string{"", "0", "-1", "1.5", "bad"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cpu-cores"), []byte(bad), 0o600))
		got, err = Cores(dir)
		require.Error(t, err, bad)
		assert.Equal(t, 1, got, bad)
	}
}

func TestRecordCores(t *testing.T) {
	hometest.Isolate(t)
	require.NoError(t, RecordCores(4))
	dir, err := DefaultDir()
	require.NoError(t, err)
	got, err := Cores(dir)
	require.NoError(t, err)
	assert.Equal(t, 4, got)
	require.Error(t, RecordCores(0))
	require.Error(t, RecordCores(-2))
}
