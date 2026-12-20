// Package embedgpu defines GPU probe reports and their shared helpers.
package embedgpu

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strconv"
	"strings"

	"go.kenn.io/kit/internal/binaryprobe"
)

// Schema versions the --probe-gpu JSON payload.
const Schema = 1

// PCI vendor IDs used to identify GPU families without loading vendor drivers.
const (
	VendorAMD    uint32 = 0x1002
	VendorNVIDIA uint32 = 0x10de
	VendorIntel  uint32 = 0x8086
)

// Report is the versioned, fact-only --probe-gpu response. An unavailable
// driver is recorded as data, not a failed probe process, so callers can
// select cross-vendor or CPU fallbacks from the same report.
type Report struct {
	Schema  int      `json:"schema"`
	GOOS    string   `json:"goos"`
	GOARCH  string   `json:"goarch"`
	NVIDIA  NVIDIA   `json:"nvidia"`
	Vendors []Vendor `json:"vendors,omitempty"`
}

// NVIDIA describes the NVIDIA driver and CUDA devices visible on the host.
type NVIDIA struct {
	Driver     string   `json:"driver,omitempty"`
	CUDADriver int      `json:"cuda_driver,omitempty"`
	WSL        bool     `json:"wsl,omitempty"`
	Devices    []Device `json:"devices"`
	Error      string   `json:"error,omitempty"`
}

// Device identifies one CUDA ordinal and its compute capability.
type Device struct {
	Index       int    `json:"index"`
	Name        string `json:"name"`
	CC          string `json:"cc"`
	UUID        string `json:"uuid,omitempty"`
	MemoryBytes uint64 `json:"memory_bytes,omitempty"`
	TCC         bool   `json:"tcc,omitempty"`
}

// Vendor identifies a non-software GPU adapter discovered from OS enumeration
// (DXGI on Windows, /sys/class/drm on Linux) without loading vendor drivers.
type Vendor struct {
	VendorID uint32 `json:"vendor_id"`
	Name     string `json:"name,omitempty"`
}

// HasVendor reports whether the probe observed a hardware adapter for vendorID.
func (r Report) HasVendor(vendorID uint32) bool {
	for _, v := range r.Vendors {
		if v.VendorID == vendorID {
			return true
		}
	}
	return false
}

// Capability parses a CUDA compute capability string such as "8.9" or "12.0"
// into an integer major*10+minor (e.g. 89, 120).
func Capability(value string) (int, bool) {
	major, minor, ok := strings.Cut(value, ".")
	if !ok {
		return 0, false
	}
	a, errA := strconv.Atoi(major)
	b, errB := strconv.Atoi(minor)
	if errA != nil || errB != nil || a < 0 || b < 0 || b > 9 {
		return 0, false
	}
	return a*10 + b, true
}

// CompareVersion compares dotted numeric driver versions such as "580.88" and
// "590.48.01".
func CompareVersion(a, b string) int {
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := range max(len(left), len(right)) {
		var x, y int
		if i < len(left) {
			x, _ = strconv.Atoi(left[i])
		}
		if i < len(right) {
			y, _ = strconv.Atoi(right[i])
		}
		if c := cmp.Compare(x, y); c != 0 {
			return c
		}
	}
	return 0
}

// DecodeReport parses the JSON that kennembed --probe-gpu prints. It rejects
// another schema and a report for another platform, and returns an empty
// device list rather than nil.
func DecodeReport(data []byte) (Report, error) {
	var report Report
	if err := json.Unmarshal(data, &report); err != nil {
		return Report{}, err
	}
	if report.Schema != Schema || report.GOOS != runtime.GOOS || report.GOARCH != runtime.GOARCH {
		return Report{}, errors.New("GPU probe platform or schema mismatch")
	}
	if report.NVIDIA.Devices == nil {
		report.NVIDIA.Devices = []Device{}
	}
	return report, nil
}

// Run executes a bounded GPU probe and validates its report.
func Run(ctx context.Context, executable string, args []string) (Report, error) {
	out, err := binaryprobe.Run(ctx, executable, args)
	if err != nil {
		return Report{}, err
	}
	return DecodeReport(out)
}
