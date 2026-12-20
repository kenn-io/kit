package systempath

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRead(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	path, err := Read()
	require.NoError(t, err)
	system32 := filepath.Join(os.Getenv("SystemRoot"), "System32")
	found := false
	for _, entry := range filepath.SplitList(path) {
		if strings.EqualFold(filepath.Clean(entry), filepath.Clean(system32)) {
			found = true
			break
		}
	}
	assert.True(t, found, "user environment PATH must include System32")
}
