package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/hometest"
	"go.kenn.io/kit/internal/embedgpu"
	"go.kenn.io/kit/kennembed/embedserver"
	"go.kenn.io/kit/provenance"
)

// execute runs kennembed with args in an isolated home and environment, so
// the real ~/.kenn/kennembed.toml and KENNEMBED_* variables never leak in.
func execute(t *testing.T, args []string, serve func(context.Context, embedserver.Options) error) (code int, stdout, stderr string) {
	t.Helper()
	cmd := newCommand(serve)
	var out, errOut bytes.Buffer
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	code = exitCode(cmd, cmd.ExecuteContext(t.Context()))
	return code, out.String(), errOut.String()
}

func isolate(t *testing.T) string {
	t.Helper()
	home := hometest.Isolate(t)
	for _, s := range configSettings {
		name := "KENNEMBED_" + strings.ToUpper(s.key)
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
	return home
}

func writeConfig(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
}

func capture(got *embedserver.Options) func(context.Context, embedserver.Options) error {
	return func(_ context.Context, opts embedserver.Options) error {
		*got = opts
		return nil
	}
}

func TestConfigFileRelativePathsFollowTheFile(t *testing.T) {
	home := isolate(t)
	kenn := filepath.Join(home, ".kenn")
	library := filepath.Join(home, "opt", "libonnxruntime.so")
	// TOML literal strings keep Windows backslashes as written.
	writeConfig(t, filepath.Join(kenn, "kennembed.toml"), "data_dir = \"data\"\nlibrary = '"+library+"'\nmodel = \"./models/custom.gguf\"\n")
	var got embedserver.Options
	code, _, _ := execute(t, nil, capture(&got))
	require.Equal(t, 0, code)
	assert.Equal(t, embedserver.Options{
		DataDir:      filepath.Join(kenn, "data"),
		Library:      library,
		DefaultModel: filepath.Join(kenn, "models", "custom.gguf"),
	}, got)

	// A file beside the config counts without a path-like name, from any
	// working directory.
	blob := filepath.Join(kenn, "blobs", "sha256-0123")
	writeConfig(t, blob, "GGUF")
	writeConfig(t, filepath.Join(kenn, "kennembed.toml"), "model = \"blobs/sha256-0123\"\n")
	t.Chdir(t.TempDir())
	code, _, _ = execute(t, nil, capture(&got))
	require.Equal(t, 0, code)
	assert.Equal(t, blob, got.DefaultModel)

	// A home path expands; a file whose name merely starts with ~ is beside
	// the config like any other relative name.
	for model, want := range map[string]string{
		"~/models/custom.gguf": filepath.Join(home, "models", "custom.gguf"),
		"~custom.gguf":         filepath.Join(kenn, "~custom.gguf"),
	} {
		writeConfig(t, filepath.Join(kenn, "kennembed.toml"), "model = \""+model+"\"\n")
		code, _, _ = execute(t, nil, capture(&got))
		require.Equal(t, 0, code)
		assert.Equal(t, want, got.DefaultModel, model)
	}

	// A relative flag value is not anchored to the config file.
	code, _, _ = execute(t, []string{"--model", "./other.gguf"}, capture(&got))
	require.Equal(t, 0, code)
	assert.Equal(t, "./other.gguf", got.DefaultModel)
}

func TestConfigFileErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		explicit   bool
		wantCode   int
	}{
		{name: "missing default file is fine"},
		{name: "missing --config file", explicit: true, wantCode: 2},
		{name: "negative limit", body: "max_gpu_batches = -1", wantCode: 2},
		{name: "fractional limit", body: "requests_per_second = 0.5", wantCode: 2},
		{name: "boolean limit", body: "max_pending_tokens = false", wantCode: 2},
		{name: "unknown key", body: "default_model = \"org/a:Q8_0\"\n", wantCode: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := isolate(t)
			var args []string
			if tc.explicit {
				args = []string{"--config", filepath.Join(home, "missing.toml")}
			}
			if tc.body != "" {
				writeConfig(t, filepath.Join(home, ".kenn", "kennembed.toml"), tc.body)
			}
			served := false
			code, _, stderr := execute(t, args, func(context.Context, embedserver.Options) error {
				served = true
				return nil
			})
			assert.Equal(t, tc.wantCode, code)
			assert.Equal(t, tc.wantCode == 0, served)
			if tc.wantCode != 0 {
				assert.Contains(t, stderr, "kennembed:")
			}
		})
	}
}

func TestServeErrorExitsOneWithoutReprinting(t *testing.T) {
	isolate(t)
	code, _, stderr := execute(t, nil, func(context.Context, embedserver.Options) error {
		return errors.New("serve failed")
	})
	assert.Equal(t, 1, code)
	assert.Empty(t, stderr, "Serve owns returned-error printing")
}

func TestVersionJSON(t *testing.T) {
	home := isolate(t)
	writeConfig(t, filepath.Join(home, ".kenn", "kennembed.toml"), "not toml [")
	code, stdout, stderr := execute(t, []string{"--version-json"}, func(context.Context, embedserver.Options) error {
		require.Fail(t, "--version-json must not serve")
		return nil
	})
	require.Equal(t, 0, code, stderr)
	var info provenance.Info
	require.NoError(t, json.Unmarshal([]byte(stdout), &info))
	assert.Equal(t, provenance.SchemaVersion, info.SchemaVersion)
	assert.Empty(t, info.Distribution, "developer builds are not release bundles")
	assert.True(t, info.BuildTime.IsZero(), "source time is not a build time")
}

func TestProbeGPU(t *testing.T) {
	// A broken config file must not stop the probe, which needs no settings.
	home := isolate(t)
	writeConfig(t, filepath.Join(home, ".kenn", "kennembed.toml"), "not toml [")
	code, stdout, _ := execute(t, []string{"--probe-gpu"}, func(context.Context, embedserver.Options) error {
		require.Fail(t, "--probe-gpu must not serve")
		return nil
	})
	require.Equal(t, 0, code)
	var report embedgpu.Report
	require.NoError(t, json.Unmarshal([]byte(stdout), &report))
	assert.Equal(t, embedgpu.Schema, report.Schema)
}

func TestResolveLocalModel(t *testing.T) {
	isolate(t)
	gguf := filepath.Join(t.TempDir(), "local-blob")
	require.NoError(t, os.WriteFile(gguf, append([]byte("GGUF"), make([]byte, 16)...), 0o600))
	code, stdout, _ := execute(t, []string{"--resolve-model", gguf, "--offline"}, func(context.Context, embedserver.Options) error {
		require.Fail(t, "--resolve-model must not serve")
		return nil
	})
	require.Equal(t, 0, code)
	assert.Equal(t, gguf, strings.TrimSpace(stdout))
}

func TestThroughputSettings(t *testing.T) {
	home := isolate(t)
	writeConfig(t, filepath.Join(home, ".kenn", "kennembed.toml"), `
max_gpu_batches = 3
max_resident_models = 3
max_concurrent_loads = 2
max_pending_requests = 16
max_pending_inputs = 100
max_pending_tokens = 10000
requests_per_second = 5
`)
	t.Setenv("KENNEMBED_MAX_GPU_BATCHES", "2")
	t.Setenv("KENNEMBED_MAX_PENDING_INPUTS", "80")
	var got embedserver.Options
	code, _, stderr := execute(t, []string{"--max-gpu-batches=1", "--requests-per-second=0"}, capture(&got))
	require.Equal(t, 0, code, stderr)
	assert.Equal(t, embedserver.Limits{
		MaxGPUBatches: 1, MaxResidentModels: 3, MaxConcurrentLoads: 2, MaxPendingRequests: 16,
		MaxPendingInputs: 80, MaxPendingTokens: 10000,
	}, got.Limits)
	t.Setenv("KENNEMBED_MAX_PENDING_INPUTS", "bad")
	code, _, _ = execute(t, nil, capture(&got))
	assert.Equal(t, 2, code)
}
