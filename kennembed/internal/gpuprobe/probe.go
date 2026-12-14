package gpuprobe

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"go.kenn.io/kit/internal/embedgpu"
)

func newReport(nvidia embedgpu.NVIDIA, vendors []embedgpu.Vendor) embedgpu.Report {
	if nvidia.Devices == nil {
		nvidia.Devices = []embedgpu.Device{}
	}
	return embedgpu.Report{
		Schema:  embedgpu.Schema,
		GOOS:    runtime.GOOS,
		GOARCH:  runtime.GOARCH,
		NVIDIA:  nvidia,
		Vendors: vendors,
	}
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
func readDRMVendors(drmDir string) []embedgpu.Vendor {
	entries, err := os.ReadDir(drmDir)
	if err != nil {
		return nil
	}
	seen := make(map[uint32]bool)
	var vendors []embedgpu.Vendor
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
		vendors = append(vendors, embedgpu.Vendor{VendorID: vid, Name: vendorName(vid)})
	}
	return vendors
}

func vendorName(id uint32) string {
	switch id {
	case embedgpu.VendorAMD:
		return "AMD"
	case embedgpu.VendorNVIDIA:
		return "NVIDIA"
	case embedgpu.VendorIntel:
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

func probeNVIDIA(ctx context.Context, wsl bool, api cudaAPI) embedgpu.NVIDIA {
	n := embedgpu.NVIDIA{
		WSL:     wsl,
		Devices: []embedgpu.Device{},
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
		n.Devices = append(n.Devices, embedgpu.Device{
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
