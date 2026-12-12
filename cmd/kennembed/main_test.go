package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedserver"
	"go.kenn.io/kit/internal/embedgpu"
)

func TestRun(t *testing.T) {
	for _, tt := range []struct {
		name      string
		args      []string
		serveErr  error
		wantCode  int
		wantCalls int
		wantOpts  embedserver.Options
	}{
		{name: "help", args: []string{"-h"}},
		{name: "unknown flag", args: []string{"-unknown"}, wantCode: 2},
		{name: "positional argument", args: []string{"model"}, wantCode: 2},
		{
			name:      "configured options",
			args:      []string{"-listen", "127.0.0.1:8080", "-data-dir", "data", "-library", "runtime.so", "-model", "/models/custom.gguf"},
			wantCalls: 1,
			wantOpts:  embedserver.Options{Listen: "127.0.0.1:8080", DataDir: "data", Library: "runtime.so", DefaultModel: "/models/custom.gguf"},
		},
		{name: "defaults", wantCalls: 1},
		{name: "serve error", serveErr: errors.New("serve failed"), wantCode: 1, wantCalls: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var output *os.File
			if tt.serveErr != nil {
				var err error
				output, err = os.CreateTemp(t.TempDir(), "stderr")
				require.NoError(t, err)
				defer output.Close()
				stderr := os.Stderr
				os.Stderr = output
				defer func() { os.Stderr = stderr }()
			}
			calls := 0
			code := run(tt.args, func(_ context.Context, opts embedserver.Options) error {
				calls++
				assert.Equal(t, tt.wantOpts, opts)
				return tt.serveErr
			})
			assert.Equal(t, tt.wantCode, code)
			assert.Equal(t, tt.wantCalls, calls)
			if tt.serveErr != nil {
				printed, err := os.ReadFile(output.Name())
				require.NoError(t, err)
				assert.Empty(t, printed, "Serve owns returned-error printing")
			}
		})
	}
}

func TestRunProbeGPU(t *testing.T) {
	output, err := os.CreateTemp(t.TempDir(), "stdout")
	require.NoError(t, err)
	defer output.Close()
	stdout := os.Stdout
	os.Stdout = output
	defer func() { os.Stdout = stdout }()

	calls := 0
	code := run([]string{"--probe-gpu"}, func(context.Context, embedserver.Options) error {
		calls++
		return nil
	})
	assert.Equal(t, 0, code)
	assert.Equal(t, 0, calls)

	data, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	var report embedgpu.Report
	require.NoError(t, json.Unmarshal(data, &report))
	assert.Equal(t, embedgpu.Schema, report.Schema)
}

func TestRunResolveLocalModel(t *testing.T) {
	gguf := filepath.Join(t.TempDir(), "local-blob")
	require.NoError(t, os.WriteFile(gguf, append([]byte("GGUF"), make([]byte, 16)...), 0o600))

	output, err := os.CreateTemp(t.TempDir(), "stdout")
	require.NoError(t, err)
	defer output.Close()
	stdout := os.Stdout
	os.Stdout = output
	defer func() { os.Stdout = stdout }()

	calls := 0
	code := run([]string{"-resolve-model", gguf, "-offline"}, func(context.Context, embedserver.Options) error {
		calls++
		return nil
	})
	assert.Equal(t, 0, code)
	assert.Equal(t, 0, calls)

	data, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	assert.Equal(t, gguf, strings.TrimSpace(string(data)))
}
