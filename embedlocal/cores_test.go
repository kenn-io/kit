package embedlocal

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCores(t *testing.T) {
	dir := t.TempDir()
	got, err := Cores(dir)
	require.NoError(t, err)
	assert.Equal(t, 1, got, "missing file")

	for contents, want := range map[string]int{"3\n": 3, "\t2": 2, "100000000": 100000000} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cpu-cores"), []byte(contents), 0o600))
		got, err = Cores(dir)
		require.NoError(t, err)
		assert.Equal(t, want, got, contents)
	}
	for _, bad := range []string{"", "x", "0", "-2", "1.5"} {
		require.NoError(t, os.WriteFile(filepath.Join(dir, "cpu-cores"), []byte(bad), 0o600))
		got, err = Cores(dir)
		require.Error(t, err, bad)
		assert.Equal(t, 1, got, bad)
	}
}

func TestRecordCores(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	require.NoError(t, RecordCores(4))
	dir := filepath.Join(home, ".kenn", "embeddings")
	got, err := Cores(dir)
	require.NoError(t, err)
	assert.Equal(t, 4, got)
	require.Error(t, RecordCores(0))
}
