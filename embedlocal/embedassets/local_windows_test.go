package embedassets

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/fsname"
)

func TestLocalModelPathRefusesForwardSlashShare(t *testing.T) {
	_, local, err := LocalModelPath(`//server/share/m.gguf`)
	assert.True(t, local)
	require.ErrorIs(t, err, fsname.ErrNotPortable)
}

// Long-path and 8.3 forms name local files. GitHub's Windows runners report
// TEMP as C:\Users\RUNNER~1\..., so t.TempDir paths exercise the short form.
func TestLocalModelPathAllowsLocalWindowsForms(t *testing.T) {
	model := filepath.Join(t.TempDir(), "embed.gguf")
	require.NoError(t, os.WriteFile(model, []byte("GGUF"), 0o600))
	for _, ref := range []string{model, `\\?\` + model} {
		t.Run(ref, func(t *testing.T) {
			got, local, err := LocalModelPath(ref)
			require.NoError(t, err)
			assert.True(t, local)
			assert.NotEmpty(t, got)
		})
	}
}
