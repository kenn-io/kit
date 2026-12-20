package embedassets

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/fsname"
	"go.kenn.io/kit/hometest"
)

func TestLocalModelPath(t *testing.T) {
	dir := t.TempDir()
	model := filepath.Join(dir, "embed.gguf")
	require.NoError(t, os.WriteFile(model, []byte("GGUF"), 0o600))
	blob := filepath.Join(dir, "sha256-0123")
	require.NoError(t, os.WriteFile(blob, []byte("GGUF"), 0o600))

	for _, tc := range []struct {
		name      string
		ref       string
		wantLocal bool
		wantPath  string
	}{
		{name: "absolute gguf path", ref: model, wantLocal: true, wantPath: model},
		{name: "extensionless blob", ref: blob, wantLocal: true, wantPath: blob},
		{name: "hf ref", ref: "Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0"},
		{name: "ollama ref", ref: "ollama:nomic-embed-text"},
		{name: "empty", ref: "  "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, local, err := LocalModelPath(tc.ref)
			require.NoError(t, err)
			assert.Equal(t, tc.wantLocal, local)
			assert.Equal(t, tc.wantPath, got)
		})
	}
}

func TestLocalModelPathFindsBareRelativeFile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "blob"), []byte("GGUF"), 0o600))
	t.Chdir(dir)
	got, local, err := LocalModelPath("blob")
	require.NoError(t, err)
	assert.True(t, local)
	assert.Equal(t, filepath.Join(dir, "blob"), got)
}

// A network share path must fail lexically. On Windows, a stat or open of
// \\server\share sends the user's credentials to that server.
func TestLocalModelPathRefusesNetworkShares(t *testing.T) {
	for _, ref := range []string{`\\server\share\m.gguf`, `\\?\UNC\server\share\m.gguf`} {
		t.Run(ref, func(t *testing.T) {
			_, local, err := LocalModelPath(ref)
			assert.True(t, local)
			require.ErrorIs(t, err, fsname.ErrNotPortable)
			assert.False(t, ValidTextModelName(ref))
		})
	}
}

func TestLocalModelPathExpandsHome(t *testing.T) {
	home := hometest.Isolate(t)
	got, local, err := LocalModelPath("~/models/embed.gguf")
	require.NoError(t, err)
	assert.True(t, local)
	assert.Equal(t, filepath.Join(home, "models", "embed.gguf"), got)
}
