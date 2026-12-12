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

	// Hold a handle to the stub library so dlclose inside release() does not
	// unload the library and reset its static create/release/plugin counters.
	hold, err := openLibrary(library)
	require.NoError(t, err)
	t.Cleanup(func() { _ = closeLibrary(hold) })
	sym, err := librarySymbol(hold, "stub_counts")
	require.NoError(t, err)
	var counts func(int32) int32
	purego.RegisterFunc(&counts, sym)

	rt1, err := acquireORTRuntime(library)
	require.NoError(t, err)
	rt2, err := acquireORTRuntime(library)
	require.NoError(t, err)
	assert.Same(t, rt1, rt2, "sessions on the same library must share one ortRuntime")
	assert.Equal(t, rt1.env, rt2.env)
	assert.Equal(t, int32(1), counts(0), "shared runtime must create OrtEnv once")
	assert.Equal(t, int32(0), counts(1), "active sessions must not release OrtEnv")

	// First close leaves the shared OrtEnv alive for the remaining active session.
	require.NoError(t, rt1.release())
	assert.Equal(t, int32(0), counts(1), "first close must not release shared OrtEnv")
	assert.NotZero(t, rt2.env)

	// Last close of an unpinned runtime releases OrtEnv exactly once.
	require.NoError(t, rt2.release())
	assert.Equal(t, int32(1), counts(1), "last close must release unpinned OrtEnv exactly once")
	assert.Zero(t, rt2.env)

	// Re-acquire and register plugins twice each: each plugin registers once,
	// without triggering extra OrtEnv releases, and pinning suppresses release
	// even after the last close.
	rt3, err := acquireORTRuntime(library)
	require.NoError(t, err)
	t.Cleanup(func() {
		ortRuntimesMu.Lock()
		delete(ortRuntimes, rt3.path)
		ortRuntimesMu.Unlock()
		_ = closeLibrary(rt3.library)
	})
	rt4, err := acquireORTRuntime(library)
	require.NoError(t, err)
	assert.Same(t, rt3, rt4)
	assert.Equal(t, int32(2), counts(0), "re-acquiring after full release must create a new OrtEnv")
	assert.Equal(t, int32(1), counts(1), "re-acquiring must not release OrtEnv")

	require.NoError(t, rt3.registerPlugin("TestEP", "/fake/plugin.so", nil, nil))
	require.NoError(t, rt3.registerPlugin("TestEP", "/fake/plugin.so", nil, nil))
	assert.Equal(t, int32(1), counts(2), "plugin registration must be idempotent")
	assert.Equal(t, int32(1), counts(1), "plugin registration must not release OrtEnv")

	require.NoError(t, rt3.registerPlugin("OtherEP", "/fake/other.so", nil, nil))
	require.NoError(t, rt3.registerPlugin("OtherEP", "/fake/other.so", nil, nil))
	assert.Equal(t, int32(2), counts(2), "each distinct plugin must register once")
	assert.Equal(t, int32(1), counts(1), "registering another plugin must not release OrtEnv")
	assert.True(t, rt3.pinned)

	require.NoError(t, rt3.release())
	assert.Equal(t, int32(1), counts(1), "first close of pinned runtime must not release OrtEnv")
	require.NoError(t, rt4.release())
	assert.Equal(t, int32(1), counts(1), "last close of pinned runtime must not release OrtEnv")
	assert.NotZero(t, rt3.env, "pinned runtime must keep OrtEnv alive after release")
}
