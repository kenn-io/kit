//go:build linux || darwin

package embedserver

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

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
	// The ready path is compiled in rather than passed through the
	// environment: without cgo on Linux, os.Setenv does not reach the C
	// library's getenv. strconv.Quote's escapes are valid in a C string
	// literal for this ASCII temporary path.
	readyFile := filepath.Join(dir, "stub.ready")
	code := `
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <time.h>

static char *dupstr(const char *s) {
    size_t n = strlen(s);
    char *p = (char *)malloc(n + 1);
    if (p) memcpy(p, s, n + 1);
    return p;
}

int kenn_hf_resolve(const char *hf_repo, int offline, const int32_t *cancel_flag, char **out_path, char **out_err) {
    if (out_path) *out_path = NULL;
    if (out_err) *out_err = NULL;
    if (strcmp(hf_repo, "slow/repo:Q8_0") == 0) {
        FILE *f = fopen(` + strconv.Quote(readyFile) + `, "wb");
        if (f) fclose(f);
        struct timespec ts = {0, 5000000};
        for (int i = 0; i < 4000; i++) {
            if (cancel_flag && __atomic_load_n(cancel_flag, __ATOMIC_ACQUIRE) != 0) {
                if (out_err) *out_err = dupstr("cancelled in stub");
                return 1;
            }
            nanosleep(&ts, NULL);
        }
        if (out_path) *out_path = dupstr("/cached/slow.gguf");
        return 0;
    }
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

	p, err := shim.resolveRef(t.Context(), "org/model:Q8_0", true)
	require.NoError(t, err)
	assert.Equal(t, "/cached/offline.gguf", p)

	p, err = shim.resolveRef(t.Context(), "org/model:Q8_0", false)
	require.NoError(t, err)
	assert.Equal(t, "/cached/online.gguf", p)

	_, err = shim.resolveRef(t.Context(), "fail/repo:Q8_0", true)
	require.EqualError(t, err, "offline cache miss")

	_, err = shim.resolveRef(t.Context(), "fail/repo:Q8_0", false)
	require.EqualError(t, err, "upstream 404")

	// Cancellation sets the atomic flag while the stub is running and returns context.Canceled.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, resolveErr := shim.resolveRef(ctx, "slow/repo:Q8_0", false)
		done <- resolveErr
	}()
	require.Eventually(t, func() bool {
		_, statErr := os.Stat(readyFile)
		return statErr == nil
	}, 5*time.Second, 5*time.Millisecond)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)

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
