// Package embedgpu describes GPU hardware and selects verified runtime packs.
// Probing runs only in the server's short-lived --probe-gpu child process.
package embedgpu

import (
	"cmp"
	"runtime"
	"strconv"
	"strings"
)

// Schema versions the probe and runtime selection records.
const Schema = 1

// Report is the versioned --probe-gpu response. An unavailable driver is data,
// not a failed probe process, so installers can retain cross-vendor fallbacks.
type Report struct {
	Schema  int               `json:"schema"`
	GOOS    string            `json:"goos"`
	GOARCH  string            `json:"goarch"`
	NVIDIA  NVIDIA            `json:"nvidia"`
	Packs   []string          `json:"packs"`
	Skipped map[string]string `json:"skipped"`
}

// NVIDIA describes the driver and devices visible to CUDA.
type NVIDIA struct {
	Driver     string   `json:"driver"`
	CUDADriver int      `json:"cuda_driver"`
	WSL        bool     `json:"wsl"`
	Devices    []Device `json:"devices"`
	Error      string   `json:"error"`
}

// Device identifies one CUDA ordinal and its runtime requirements.
type Device struct {
	Index       int    `json:"index"`
	Name        string `json:"name"`
	CC          string `json:"cc"`
	UUID        string `json:"uuid"`
	MemoryBytes uint64 `json:"memory_bytes"`
	TCC         bool   `json:"tcc"`
}

func report(nvidia NVIDIA) Report {
	r := Report{Schema: Schema, GOOS: runtime.GOOS, GOARCH: runtime.GOARCH, NVIDIA: nvidia}
	r.Packs, r.Skipped = SelectPacks(r)
	return r
}

// SelectPacks orders candidate NVIDIA runtimes without loading native code.
// CUDA packs cover Turing and newer; older architectures are out of scope.
func SelectPacks(r Report) ([]string, map[string]string) {
	skipped := make(map[string]string)
	if r.GOARCH != "amd64" || (r.GOOS != "windows" && r.GOOS != "linux") {
		skipped["nvidia-cuda12"] = "no NVIDIA runtime pack for this platform"
		return []string{}, skipped
	}
	var rtx, modern bool
	for _, device := range r.NVIDIA.Devices {
		cc, ok := capability(device.CC)
		if !ok || cc < 75 || cc >= 130 || cc >= 110 && cc < 120 {
			continue
		}
		if r.NVIDIA.CUDADriver >= 12000 {
			modern = true
		}
		floor := "580.88"
		if r.GOOS == "linux" {
			floor = "590.48.01"
		}
		if (cc == 86 || cc == 89 || cc >= 120) && !device.TCC && !r.NVIDIA.WSL &&
			r.NVIDIA.CUDADriver >= 13000 && versionCompare(r.NVIDIA.Driver, floor) >= 0 {
			rtx = true
		}
	}
	var packs []string
	if rtx {
		packs = append(packs, "nvidia-trtrtx")
	} else {
		skipped["nvidia-trtrtx"] = "requires a supported RTX architecture, compatible driver and graphics device"
		if r.NVIDIA.WSL {
			skipped["nvidia-trtrtx"] = "WSL: ORT plugin discovery cannot identify the GPU"
		}
	}
	if modern {
		packs = append(packs, "nvidia-cuda12")
	}
	if !modern {
		skipped["nvidia-cuda12"] = "requires compute capability 7.5 or newer and a CUDA 12 compatible driver"
	}
	return append([]string{}, packs...), skipped
}

func capability(value string) (int, bool) {
	major, minor, ok := strings.Cut(value, ".")
	a, errA := strconv.Atoi(major)
	b, errB := strconv.Atoi(minor)
	return a*10 + b, ok && errA == nil && errB == nil && a >= 0 && b >= 0 && b <= 9
}

func versionCompare(a, b string) int {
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
