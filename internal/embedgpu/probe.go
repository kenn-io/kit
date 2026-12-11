// Package embedgpu probes host GPU hardware and reports factual capabilities.
// Probing runs only in the server's short-lived --probe-gpu child process so
// installers and callers never load GPU drivers into their own process.
package embedgpu

import (
	"cmp"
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
