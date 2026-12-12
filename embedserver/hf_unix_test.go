//go:build linux || darwin

package embedserver

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHFShimLoadResolveAndErrorPropagation(t *testing.T) {
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler required for the HF shim fixture")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "stub_hf.c")
	lib := filepath.Join(dir, hfShimLibraryName())
	code := `
#include <stdlib.h>
#include <string.h>

static char *dupstr(const char *s) {
    size_t n = strlen(s);
    char *p = (char *)malloc(n + 1);
    if (p) memcpy(p, s, n + 1);
    return p;
}

int kenn_hf_resolve(const char *hf_repo, int offline, char **out_path, char **out_err) {
    if (out_path) *out_path = NULL;
    if (out_err) *out_err = NULL;
    if (strcmp(hf_repo, "fail/repo:Q8_0") == 0) {
        if (out_err) *out_err = dupstr(offline ? "offline cache miss" : "upstream 404");
        return 1;
    }
    if (out_path) {
        *out_path = dupstr(offline ? "/cached/offline.gguf" : "/cached/online.gguf");
    }
    return 0;
}

int kenn_hf_cache_dir(char **out_path, char **out_err) {
    if (out_err) *out_err = NULL;
    if (out_path) *out_path = dupstr("/tmp/fake-hf-cache");
    return 0;
}

void kenn_hf_free(char *p) {
    free(p);
}
`
	require.NoError(t, os.WriteFile(src, []byte(code), 0o600))
	out, err := exec.CommandContext(t.Context(), compiler, "-shared", "-fPIC", "-o", lib, src).CombinedOutput()
	require.NoError(t, err, "%s", out)

	shim, err := openHFShim(dir)
	require.NoError(t, err)

	p, err := shim.resolveRef("org/model:Q8_0", true)
	require.NoError(t, err)
	assert.Equal(t, "/cached/offline.gguf", p)

	p, err = shim.resolveRef("org/model:Q8_0", false)
	require.NoError(t, err)
	assert.Equal(t, "/cached/online.gguf", p)

	_, err = shim.resolveRef("fail/repo:Q8_0", true)
	require.EqualError(t, err, "offline cache miss")

	_, err = shim.resolveRef("fail/repo:Q8_0", false)
	require.EqualError(t, err, "upstream 404")

	cacheDir, err := shim.cachePath()
	require.NoError(t, err)
	assert.Equal(t, "/tmp/fake-hf-cache", cacheDir)
}

func TestHFShimMissingSymbolsFailsCleanly(t *testing.T) {
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler required for the HF shim fixture")
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "empty.c")
	lib := filepath.Join(dir, hfShimLibraryName())
	require.NoError(t, os.WriteFile(src, []byte("int unrelated(void) { return 0; }\n"), 0o600))
	out, err := exec.CommandContext(t.Context(), compiler, "-shared", "-fPIC", "-o", lib, src).CombinedOutput()
	require.NoError(t, err, "%s", out)

	_, err = openHFShim(dir)
	require.ErrorContains(t, err, hfShimLibraryName())
	require.ErrorContains(t, err, "kenn_hf_resolve")
}
