package embedlocal

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRecommend(t *testing.T) {
	tests := []struct {
		name, os, arch, rows, current, want string
		total, free                         uint64
		fail, memoryFail                    bool
	}{
		{name: "5050", os: "linux", arch: "amd64", rows: "0, 8151, 7767, 12.0, 620.70.06", want: GPUDefaultModel},
		{name: "T600", os: "linux", arch: "amd64", rows: "0, 4096, 3900, 7.5, 580.95", want: CPUDefaultModel},
		{name: "3060 6GB", os: "linux", arch: "amd64", rows: "0, 6144, 5800, 8.6, 580.95", want: CPUDefaultModel},
		{name: "CRLF", os: "linux", arch: "amd64", rows: "0, 8151, 7767, 12.0, 620.70.06\r\n1, 8151, 7767, 12.0, 620.70.06\r\n", want: GPUDefaultModel},
		{name: "unavailable field", os: "linux", arch: "amd64", rows: "0, 8151, [N/A], 12.0, 620.70.06", want: CPUDefaultModel},
		{name: "low free", os: "linux", arch: "amd64", rows: "0, 8151, 1000, 12.0, 620.70", want: CPUDefaultModel},
		{name: "old driver", os: "linux", arch: "amd64", rows: "0, 8151, 7767, 8.6, 470.10", want: CPUDefaultModel},
		{name: "pascal", os: "linux", arch: "amd64", rows: "0, 8151, 7767, 6.1, 620.70", want: CPUDefaultModel},
		{name: "mixed", os: "linux", arch: "amd64", rows: "0, 8151, 7767, 12.0, 620.70\n1, 4096, 3900, 7.5, 580.95", want: CPUDefaultModel},
		{name: "garbage", os: "linux", arch: "amd64", rows: "oops", want: CPUDefaultModel},
		{name: "empty", os: "linux", arch: "amd64", want: CPUDefaultModel},
		{name: "error", os: "linux", arch: "amd64", fail: true, want: CPUDefaultModel},
		{name: "mac", os: "darwin", arch: "arm64", total: 16 << 30, free: 1 << 30, want: GPUDefaultModel},
		{name: "mac memory unavailable", os: "darwin", arch: "arm64", total: 16 << 30, free: 1 << 30, memoryFail: true, want: CPUDefaultModel},
		{name: "small mac", os: "darwin", arch: "arm64", total: 8 << 30, free: 1 << 30, want: CPUDefaultModel},
		{name: "busy mac", os: "darwin", arch: "arm64", total: 16 << 30, free: 1, want: CPUDefaultModel},
		{name: "intel mac", os: "darwin", arch: "amd64", current: TextModel, want: TextModel},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			current := tt.current
			if current == "" {
				current = CPUDefaultModel
			}
			got, err := recommend(tt.os, tt.arch, func() ([]byte, error) {
				if tt.fail {
					return nil, errors.New("missing")
				}
				return []byte(tt.rows), nil
			}, func() (uint64, uint64, bool) { return tt.total, tt.free, !tt.memoryFail }, current)
			require.NoError(t, err)
			want, ok := TextInfoFor(tt.want)
			require.True(t, ok)
			assert.Equal(t, want, got)
		})
	}
	assert.False(t, fasterThanCPU(HardwareT600))
	assert.True(t, fasterThanCPU(HardwareA4000))
	_, err := recommend("", "", nil, nil, "unknown")
	require.Error(t, err)
}

func TestRecommendOCR(t *testing.T) {
	for _, tc := range []struct {
		name, os, arch, rows, want string
		err                        error
	}{
		{name: "4 GB NVIDIA", os: "linux", arch: "amd64", rows: "0, 4096, 3900, 7.5, 580.95", want: OCRModel},
		{name: "Windows NVIDIA", os: "windows", arch: "amd64", rows: "0, 8151, 7767, 12.0, 620.70.06\r\n", want: OCRModel},
		{name: "no cards", os: "linux", arch: "amd64", rows: "No devices were found", want: TinyOCRModel},
		{name: "empty", os: "linux", arch: "amd64", want: TinyOCRModel},
		{name: "failure", os: "linux", arch: "amd64", err: errors.New("missing"), want: TinyOCRModel},
		{name: "Apple silicon", os: "darwin", arch: "arm64", want: OCRModel},
		{name: "Intel Mac", os: "darwin", arch: "amd64", want: TinyOCRModel},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := recommendOCR(tc.os, tc.arch, func() ([]byte, error) { return []byte(tc.rows), tc.err })
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestRecommendedModelsCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := RecommendedTextModel(ctx, CPUDefaultModel)
	require.ErrorIs(t, err, context.Canceled)
	_, err = RecommendedOCRModel(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestRecommendedModelsProbe(t *testing.T) {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
		t.Skip("linux amd64 only")
	}
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "nvidia-smi"), []byte("#!/bin/sh\nprintf '0, 8151, 7767, 12.0, 620.70.06\\n'\n"), 0o755))
	t.Setenv("PATH", dir)
	t.Setenv("CUDA_VISIBLE_DEVICES", "0")
	got, err := RecommendedTextModel(t.Context(), CPUDefaultModel)
	require.NoError(t, err)
	assert.Equal(t, GPUDefaultModel, got.Name)
	assert.EqualValues(t, 333590944, got.DownloadBytes)
	reader, err := RecommendedOCRModel(t.Context())
	require.NoError(t, err)
	assert.Equal(t, OCRModel, reader)
	for _, visible := range []string{"-1", ""} {
		t.Run("hidden="+visible, func(t *testing.T) {
			t.Setenv("CUDA_VISIBLE_DEVICES", visible)
			got, err := RecommendedTextModel(t.Context(), TextModel)
			require.NoError(t, err)
			assert.Equal(t, TextModel, got.Name)
			reader, err := RecommendedOCRModel(t.Context())
			require.NoError(t, err)
			assert.Equal(t, TinyOCRModel, reader)
		})
	}
	t.Setenv("PATH", t.TempDir())
	got, err = RecommendedTextModel(t.Context(), CPUDefaultModel)
	require.NoError(t, err)
	assert.Equal(t, CPUDefaultModel, got.Name)
	assert.EqualValues(t, 62523136, got.DownloadBytes)
}
