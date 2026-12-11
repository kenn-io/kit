package embedgpu

import (
	"context"
	"encoding/json/v2"
	"errors"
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

type fakeCUDADevice struct {
	handle   int32
	name     string
	major    int32
	minor    int32
	tcc      int32
	memBytes uint64
	uuid     [16]byte
	getErr   error
	attrErr  error
	nameErr  error
	memErr   error
	uuidErr  error
}

func makeFakeCUDAAPI(cudaDriver int, driver string, queryTCC bool, devices []fakeCUDADevice) cudaAPI {
	byHandle := make(map[int32]fakeCUDADevice, len(devices))
	for _, d := range devices {
		byHandle[d.handle] = d
	}
	return cudaAPI{
		init:             func() error { return nil },
		driverGetVersion: func() (int, error) { return cudaDriver, nil },
		driverVersion:    func() string { return driver },
		deviceGetCount:   func() (int, error) { return len(devices), nil },
		deviceGet: func(index int) (int32, error) {
			d := devices[index]
			if d.getErr != nil {
				return 0, d.getErr
			}
			return d.handle, nil
		},
		deviceGetAttr: func(attr, dev int32) (int32, error) {
			d := byHandle[dev]
			if d.attrErr != nil {
				return 0, d.attrErr
			}
			switch attr {
			case cuAttrComputeCapabilityMajor:
				return d.major, nil
			case cuAttrComputeCapabilityMinor:
				return d.minor, nil
			case cuAttrTCCDriver:
				return d.tcc, nil
			default:
				return 0, errors.New("unexpected attribute")
			}
		},
		deviceGetName: func(dev int32) (string, error) {
			d := byHandle[dev]
			if d.nameErr != nil {
				return "", d.nameErr
			}
			return d.name, nil
		},
		deviceTotalMem: func(dev int32) (uint64, error) {
			d := byHandle[dev]
			if d.memErr != nil {
				return 0, d.memErr
			}
			return d.memBytes, nil
		},
		deviceGetUUID: func(dev int32) ([16]byte, error) {
			d := byHandle[dev]
			if d.uuidErr != nil {
				return [16]byte{}, d.uuidErr
			}
			return d.uuid, nil
		},
		queryTCC: queryTCC,
	}
}

func TestProbeNVIDIASuccess(t *testing.T) {
	uuid0 := [16]byte{0x01, 0x23, 0x45, 0x67, 0x89, 0xab, 0xcd, 0xef, 0x10, 0x20, 0x30, 0x40, 0x50, 0x60, 0x70, 0x80}
	uuid1 := [16]byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x00, 0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99}
	api := makeFakeCUDAAPI(13040, "580.95.05", true, []fakeCUDADevice{
		{handle: 10, name: "NVIDIA GeForce RTX 5070", major: 12, minor: 0, tcc: 0, memBytes: 12 << 30, uuid: uuid0},
		{handle: 20, name: "NVIDIA L40S", major: 8, minor: 9, tcc: 1, memBytes: 48 << 30, uuid: uuid1},
	})
	got := probeNVIDIA(t.Context(), true, api)
	assert.Empty(t, got.Error)
	assert.Equal(t, "580.95.05", got.Driver)
	assert.Equal(t, 13040, got.CUDADriver)
	assert.True(t, got.WSL)
	assert.Equal(t, []Device{
		{
			Index:       0,
			Name:        "NVIDIA GeForce RTX 5070",
			CC:          "12.0",
			UUID:        "GPU-01234567-89ab-cdef-1020-304050607080",
			MemoryBytes: 12 << 30,
			TCC:         false,
		},
		{
			Index:       1,
			Name:        "NVIDIA L40S",
			CC:          "8.9",
			UUID:        "GPU-aabbccdd-eeff-0011-2233-445566778899",
			MemoryBytes: 48 << 30,
			TCC:         true,
		},
	}, got.Devices)
}

func TestProbeNVIDIAFailures(t *testing.T) {
	t.Run("cuInit failure", func(t *testing.T) {
		api := makeFakeCUDAAPI(13040, "580.95.05", false, nil)
		api.init = func() error { return errors.New("cuInit: CUDA error 100") }
		got := probeNVIDIA(t.Context(), false, api)
		assert.Equal(t, "cuInit: CUDA error 100", got.Error)
		assert.Zero(t, got.CUDADriver)
		assert.Empty(t, got.Driver)
		assert.NotNil(t, got.Devices)
		assert.Empty(t, got.Devices)
	})

	t.Run("cuDriverGetVersion failure", func(t *testing.T) {
		api := makeFakeCUDAAPI(13040, "580.95.05", false, nil)
		api.driverGetVersion = func() (int, error) { return 0, errors.New("cuDriverGetVersion: CUDA error 3") }
		got := probeNVIDIA(t.Context(), false, api)
		assert.Equal(t, "cuDriverGetVersion: CUDA error 3", got.Error)
		assert.Zero(t, got.CUDADriver)
		assert.Empty(t, got.Devices)
	})

	t.Run("cuDeviceGetCount failure preserves driver info", func(t *testing.T) {
		api := makeFakeCUDAAPI(13040, "580.95.05", false, nil)
		api.deviceGetCount = func() (int, error) { return 0, errors.New("cuDeviceGetCount: CUDA error 999") }
		got := probeNVIDIA(t.Context(), false, api)
		assert.Equal(t, "cuDeviceGetCount: CUDA error 999", got.Error)
		assert.Equal(t, 13040, got.CUDADriver)
		assert.Equal(t, "580.95.05", got.Driver)
		assert.Empty(t, got.Devices)
	})

	t.Run("canceled context records error without calling CUDA", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		api := makeFakeCUDAAPI(13040, "580.95.05", false, nil)
		api.init = func() error {
			require.FailNow(t, "cuInit must not run when context is canceled")
			return nil
		}
		got := probeNVIDIA(ctx, false, api)
		assert.Equal(t, context.Canceled.Error(), got.Error)
		assert.NotNil(t, got.Devices)
		assert.Empty(t, got.Devices)
	})
}

func TestProbeNVIDIAPartialDeviceFailure(t *testing.T) {
	uuid0 := [16]byte{0x11, 0x11, 0x11, 0x11, 0x22, 0x22, 0x33, 0x33, 0x44, 0x44, 0x55, 0x55, 0x55, 0x55, 0x55, 0x55}
	uuid2 := [16]byte{0xaa, 0xaa, 0xaa, 0xaa, 0xbb, 0xbb, 0xcc, 0xcc, 0xdd, 0xdd, 0xee, 0xee, 0xee, 0xee, 0xee, 0xee}

	for _, tc := range []struct {
		name      string
		failedDev fakeCUDADevice
		wantErr   string
	}{
		{
			name:      "cuDeviceGet fails for middle ordinal",
			failedDev: fakeCUDADevice{handle: 11, getErr: errors.New("cuDeviceGet: CUDA error 101")},
			wantErr:   "cuDeviceGet: CUDA error 101",
		},
		{
			name:      "cuDeviceGetAttribute fails for middle ordinal",
			failedDev: fakeCUDADevice{handle: 11, attrErr: errors.New("cuDeviceGetAttribute(75): CUDA error 1")},
			wantErr:   "cuDeviceGetAttribute(75): CUDA error 1",
		},
		{
			name:      "cuDeviceTotalMem_v2 fails for middle ordinal",
			failedDev: fakeCUDADevice{handle: 11, major: 8, minor: 6, name: "Broken GPU", memErr: errors.New("cuDeviceTotalMem_v2: CUDA error 2")},
			wantErr:   "cuDeviceTotalMem_v2: CUDA error 2",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := makeFakeCUDAAPI(13040, "590.48.01", false, []fakeCUDADevice{
				{handle: 10, name: "NVIDIA RTX 4090", major: 8, minor: 9, memBytes: 24 << 30, uuid: uuid0},
				tc.failedDev,
				{handle: 12, name: "NVIDIA A100", major: 8, minor: 0, memBytes: 80 << 30, uuid: uuid2},
			})
			got := probeNVIDIA(t.Context(), false, api)
			assert.Equal(t, "590.48.01", got.Driver)
			assert.Equal(t, 13040, got.CUDADriver)
			assert.Equal(t, tc.wantErr, got.Error)
			require.Len(t, got.Devices, 2)
			assert.Equal(t, Device{
				Index:       0,
				Name:        "NVIDIA RTX 4090",
				CC:          "8.9",
				UUID:        "GPU-11111111-2222-3333-4444-555555555555",
				MemoryBytes: 24 << 30,
			}, got.Devices[0])
			assert.Equal(t, Device{
				Index:       2,
				Name:        "NVIDIA A100",
				CC:          "8.0",
				UUID:        "GPU-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
				MemoryBytes: 80 << 30,
			}, got.Devices[1])
		})
	}
}
