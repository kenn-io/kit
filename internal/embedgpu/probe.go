// Package embedgpu probes host GPU hardware and reports factual capabilities.
// Probing runs only in the server's short-lived --probe-gpu child process so
// installers and callers never load GPU drivers into their own process.
package embedgpu

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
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

func newReport(nvidia NVIDIA, vendors []Vendor) Report {
	if nvidia.Devices == nil {
		nvidia.Devices = []Device{}
	}
	return Report{
		Schema:  Schema,
		GOOS:    runtime.GOOS,
		GOARCH:  runtime.GOARCH,
		NVIDIA:  nvidia,
		Vendors: vendors,
	}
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

// detectWSL reports whether Linux kernel metadata or /dev/dxg indicates WSL2.
func detectWSL(procVersion string, hasDXG bool) bool {
	if hasDXG {
		return true
	}
	lower := strings.ToLower(procVersion)
	return strings.Contains(lower, "microsoft") || strings.Contains(lower, "wsl")
}

// parseNvidiaProcVersion extracts the numeric driver version from Linux
// /proc/driver/nvidia/version content.
func parseNvidiaProcVersion(content string) string {
	for line := range strings.SplitSeq(content, "\n") {
		_, after, ok := strings.Cut(line, "Kernel Module")
		if !ok {
			continue
		}
		for field := range strings.FieldsSeq(after) {
			if isDottedVersion(field) {
				return field
			}
		}
	}
	return ""
}

func isDottedVersion(s string) bool {
	if !strings.Contains(s, ".") {
		return false
	}
	for part := range strings.SplitSeq(s, ".") {
		if part == "" {
			return false
		}
		for i := range len(part) {
			if part[i] < '0' || part[i] > '9' {
				return false
			}
		}
	}
	return true
}

// readDRMVendors reads PCI vendor IDs from a Linux /sys/class/drm directory
// without loading any graphics driver.
func readDRMVendors(drmDir string) []Vendor {
	entries, err := os.ReadDir(drmDir)
	if err != nil {
		return nil
	}
	seen := make(map[uint32]bool)
	var vendors []Vendor
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "card") || strings.Contains(name, "-") {
			continue
		}
		if _, err := strconv.Atoi(strings.TrimPrefix(name, "card")); err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(drmDir, name, "device", "vendor"))
		if err != nil {
			continue
		}
		hexStr := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(string(raw))), "0x")
		id, err := strconv.ParseUint(hexStr, 16, 32)
		if err != nil || id == 0 {
			continue
		}
		vid := uint32(id)
		if seen[vid] {
			continue
		}
		seen[vid] = true
		vendors = append(vendors, Vendor{VendorID: vid, Name: vendorName(vid)})
	}
	return vendors
}

func vendorName(id uint32) string {
	switch id {
	case VendorAMD:
		return "AMD"
	case VendorNVIDIA:
		return "NVIDIA"
	case VendorIntel:
		return "Intel"
	default:
		return ""
	}
}

const (
	cuAttrComputeCapabilityMajor int32 = 75
	cuAttrComputeCapabilityMinor int32 = 76
	cuAttrTCCDriver              int32 = 35
)

// cudaAPI abstracts the native CUDA and NVML calls used by Linux and Windows
// probes so enumeration and partial-failure behavior can be tested without GPU
// hardware.
type cudaAPI struct {
	init             func() error
	driverGetVersion func() (int, error)
	driverVersion    func() string
	deviceGetCount   func() (int, error)
	deviceGet        func(index int) (int32, error)
	deviceGetAttr    func(attr, dev int32) (int32, error)
	deviceGetName    func(dev int32) (string, error)
	deviceTotalMem   func(dev int32) (uint64, error)
	deviceGetUUID    func(dev int32) ([16]byte, error)
	queryTCC         bool
}

func probeNVIDIA(ctx context.Context, wsl bool, api cudaAPI) NVIDIA {
	n := NVIDIA{
		WSL:     wsl,
		Devices: []Device{},
	}
	if err := ctx.Err(); err != nil {
		n.Error = err.Error()
		return n
	}
	if err := api.init(); err != nil {
		n.Error = err.Error()
		return n
	}
	version, err := api.driverGetVersion()
	if err != nil {
		n.Error = err.Error()
		return n
	}
	n.CUDADriver = version
	if api.driverVersion != nil {
		n.Driver = api.driverVersion()
	}
	count, err := api.deviceGetCount()
	if err != nil {
		n.Error = err.Error()
		return n
	}
	for index := range count {
		if err := ctx.Err(); err != nil {
			n.Error = err.Error()
			break
		}
		dev, err := api.deviceGet(index)
		if err != nil {
			n.Error = err.Error()
			continue
		}
		major, err := api.deviceGetAttr(cuAttrComputeCapabilityMajor, dev)
		if err != nil {
			n.Error = err.Error()
			continue
		}
		minor, err := api.deviceGetAttr(cuAttrComputeCapabilityMinor, dev)
		if err != nil {
			n.Error = err.Error()
			continue
		}
		var tcc int32
		if api.queryTCC {
			tcc, err = api.deviceGetAttr(cuAttrTCCDriver, dev)
			if err != nil {
				n.Error = err.Error()
				continue
			}
		}
		name, err := api.deviceGetName(dev)
		if err != nil {
			n.Error = err.Error()
			continue
		}
		memory, err := api.deviceTotalMem(dev)
		if err != nil {
			n.Error = err.Error()
			continue
		}
		uuid, err := api.deviceGetUUID(dev)
		if err != nil {
			n.Error = err.Error()
			continue
		}
		n.Devices = append(n.Devices, Device{
			Index:       index,
			Name:        name,
			CC:          strconv.Itoa(int(major)) + "." + strconv.Itoa(int(minor)),
			UUID:        formatGPUUUID(uuid),
			MemoryBytes: memory,
			TCC:         tcc != 0,
		})
	}
	return n
}

func formatGPUUUID(uuid [16]byte) string {
	return fmt.Sprintf("GPU-%x-%x-%x-%x-%x", uuid[:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:])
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
