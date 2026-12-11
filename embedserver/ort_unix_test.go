//go:build linux || darwin

package embedserver

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ebitengine/purego"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestORTRejectsUnavailableAPI24(t *testing.T) {
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler required for the runtime fixture")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "runtime.c")
	library := filepath.Join(dir, "runtime.so")
	require.NoError(t, os.WriteFile(source, []byte(`
#include <stddef.h>
#include <stdint.h>

static const void *get_api(uint32_t version) {
    if (version != 24) __builtin_trap();
    return NULL;
}

static const char *get_version(void) { return "1.23.2"; }

static const struct {
    const void *(*get_api)(uint32_t);
    const char *(*get_version)(void);
} base = {get_api, get_version};

const void *OrtGetApiBase(void) { return &base; }
`), 0o600))
	output, err := exec.CommandContext(t.Context(), compiler, "-shared", "-fPIC", "-o", library, source).CombinedOutput()
	require.NoError(t, err, "%s", output)
	_, err = openORT(library, "unused.onnx")
	require.EqualError(t, err, "ONNX Runtime API 24 unavailable")
}

func TestORTRuntimeSharesEnvAndRegistersPluginOnce(t *testing.T) {
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler required for the runtime fixture")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "stub_ort.c")
	library := filepath.Join(dir, "stub_ort.so")
	require.NoError(t, os.WriteFile(source, []byte(`
#include <stddef.h>
#include <stdint.h>

static int env_creates = 0;
static int env_releases = 0;
static int plugin_regs = 0;
static void *api_table[410];

static void *create_env(int32_t level, const char *name, void **out) {
    (void)level; (void)name;
    env_creates++;
    *out = (void *)(uintptr_t)0x1234;
    return NULL;
}
static void release_env(void *env) {
    (void)env;
    env_releases++;
}
static void *get_allocator(void **out) {
    *out = (void *)(uintptr_t)0x5678;
    return NULL;
}
static void *register_ep(void *env, const char *name, const char *path) {
    (void)env; (void)name; (void)path;
    plugin_regs++;
    return NULL;
}
static void *noop_fn(void) { return NULL; }
static const void *get_api(uint32_t version) {
    if (version != 24) return NULL;
    for (int i = 0; i < 410; i++) api_table[i] = (void *)noop_fn;
    api_table[3] = (void *)create_env;
    api_table[78] = (void *)get_allocator;
    api_table[92] = (void *)release_env;
    api_table[301] = (void *)register_ep;
    return api_table;
}
static const char *get_version(void) { return "1.32.0"; }

static const struct {
    const void *(*get_api)(uint32_t);
    const char *(*get_version)(void);
} base = {get_api, get_version};

const void *OrtGetApiBase(void) { return &base; }
int stub_counts(int which) {
    if (which == 0) return env_creates;
    if (which == 1) return env_releases;
    return plugin_regs;
}
`), 0o600))
	output, err := exec.CommandContext(t.Context(), compiler, "-shared", "-fPIC", "-o", library, source).CombinedOutput()
	require.NoError(t, err, "%s", output)

	rt1, err := acquireORTRuntime(library)
	require.NoError(t, err)
	rt2, err := acquireORTRuntime(library)
	require.NoError(t, err)
	assert.Same(t, rt1, rt2, "sessions on the same library must share one ortRuntime")
	assert.Equal(t, rt1.env, rt2.env)

	// Unpinned runtime releases OrtEnv when last reference closes.
	require.NoError(t, rt1.release())
	require.NoError(t, rt2.release())

	// Re-acquire and register a plugin twice: only one native registration call.
	rt3, err := acquireORTRuntime(library)
	require.NoError(t, err)
	sym, err := librarySymbol(rt3.library, "stub_counts")
	require.NoError(t, err)
	var counts func(int32) int32
	purego.RegisterFunc(&counts, sym)
	require.NoError(t, rt3.registerPlugin("TestEP", "/fake/plugin.so", nil, nil))
	require.NoError(t, rt3.registerPlugin("TestEP", "/fake/plugin.so", nil, nil))
	assert.Equal(t, int32(1), counts(2), "plugin registration must be idempotent")
	assert.True(t, rt3.pinned)
	// Clean up test entry from map after verifying pinned release keeps env alive.
	require.NoError(t, rt3.release())
	assert.NotZero(t, rt3.env, "pinned runtime must keep OrtEnv alive after release")
	ortRuntimesMu.Lock()
	delete(ortRuntimes, rt3.path)
	ortRuntimesMu.Unlock()
}
