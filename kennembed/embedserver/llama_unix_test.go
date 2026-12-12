//go:build linux || (darwin && arm64)

package embedserver

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLlamaClosesHandleOnMissingSymbols(t *testing.T) {
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler required for the runtime fixture")
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "unloaded")
	source := filepath.Join(dir, "stub.c")
	library := filepath.Join(dir, llamaLibrary)
	// The path is compiled in rather than passed through the environment:
	// without cgo, os.Setenv does not reach the C library's getenv.
	// strconv.Quote's escapes are valid in a C string literal for this ASCII
	// temporary path.
	stub := `
#include <stdio.h>

__attribute__((destructor))
static void on_unload(void) {
    FILE *f = fopen(` + strconv.Quote(marker) + `, "w");
    if (f != NULL) fclose(f);
}
`
	require.NoError(t, os.WriteFile(source, []byte(stub), 0o600))
	output, err := exec.CommandContext(t.Context(), compiler, "-shared", "-fPIC", "-o", library, source).CombinedOutput()
	require.NoError(t, err, "%s", output)
	_, err = openLlamaAPI(dir)
	require.ErrorContains(t, err, "load llama.cpp")
	assert.FileExists(t, marker, "failed symbol lookup must close the library handle")
}
