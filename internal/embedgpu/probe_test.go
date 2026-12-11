package embedgpu

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProbeReportFactsOnly(t *testing.T) {
	r := Probe(t.Context())
	assert.Equal(t, Schema, r.Schema)
	assert.Equal(t, runtime.GOOS, r.GOOS)
	assert.Equal(t, runtime.GOARCH, r.GOARCH)
	assert.NotNil(t, r.NVIDIA.Devices)

	data, err := json.Marshal(r)
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal(data, &raw))
	assert.NotContains(t, raw, "packs", "probe report must contain only facts, not pack decisions")
	assert.NotContains(t, raw, "skipped", "probe report must contain only facts, not selection decisions")
}

func TestCapability(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want int
		ok   bool
	}{
		{"7.5", 75, true},
		{"8.6", 86, true},
		{"8.9", 89, true},
		{"10.0", 100, true},
		{"10.3", 103, true},
		{"12.0", 120, true},
		{"12.1", 121, true},
		{"", 0, false},
		{"8", 0, false},
		{"8.10", 0, false},
		{"-1.0", 0, false},
		{"a.b", 0, false},
	} {
		got, ok := Capability(tc.in)
		assert.Equal(t, tc.ok, ok, tc.in)
		assert.Equal(t, tc.want, got, tc.in)
	}
}

func TestCompareVersion(t *testing.T) {
	assert.Negative(t, CompareVersion("575.51", "580.88"))
	assert.Zero(t, CompareVersion("580.88", "580.88.0"))
	assert.Positive(t, CompareVersion("590.48.01", "580.88"))
	assert.Positive(t, CompareVersion("590.100", "590.48.01"))
}

func TestDetectWSL(t *testing.T) {
	assert.True(t, detectWSL("Linux version 5.15.167.4-microsoft-standard-WSL2", false))
	assert.True(t, detectWSL("Linux version 6.6.0-generic", true))
	assert.False(t, detectWSL("Linux version 6.8.0-49-generic (Ubuntu)", false))
}

func TestParseNvidiaProcVersion(t *testing.T) {
	openModule := "NVRM version: NVIDIA UNIX Open Kernel Module for x86_64  580.95.05  Release Build  (dvs-builder@U22)  Mon Oct 12 10:00:00 UTC 2026\nGCC version:  gcc version 13.3.0\n"
	assert.Equal(t, "580.95.05", parseNvidiaProcVersion(openModule))
	proprietary := "NVRM version: NVIDIA UNIX x86_64 Kernel Module  580.88  Thu Oct 1 12:00:00 UTC 2026\n"
	assert.Equal(t, "580.88", parseNvidiaProcVersion(proprietary))
	assert.Empty(t, parseNvidiaProcVersion("unrelated kernel text"))
}

func TestReadDRMVendors(t *testing.T) {
	drm := t.TempDir()
	for _, entry := range []struct {
		card, vendor string
	}{
		{"card0", "0x1002\n"},
		{"card1", "0x10de\n"},
		{"card2", "0x1002\n"}, // duplicate vendor deduplicated
		{"card0-DP-1", "0x8086\n"},
		{"renderD128", "0x8086\n"},
	} {
		dir := filepath.Join(drm, entry.card, "device")
		require.NoError(t, os.MkdirAll(dir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "vendor"), []byte(entry.vendor), 0o600))
	}
	vendors := readDRMVendors(drm)
	require.Len(t, vendors, 2)
	r := Report{Vendors: vendors}
	assert.True(t, r.HasVendor(VendorAMD))
	assert.True(t, r.HasVendor(VendorNVIDIA))
	assert.False(t, r.HasVendor(VendorIntel))
}
