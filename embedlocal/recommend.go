package embedlocal

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/kit/embedlocal/embedgpu"
	"go.kenn.io/kit/internal/binaryprobe"
)

// RecommendedTextModel advises a model for a first turn-on. Probe failures
// return the current model; an unknown current model returns an error.
func RecommendedTextModel(ctx context.Context, current string) (TextInfo, error) {
	return recommend(runtime.GOOS, runtime.GOARCH, func() ([]byte, error) {
		if visible, set := os.LookupEnv("CUDA_VISIBLE_DEVICES"); set && (strings.TrimSpace(visible) == "" || strings.TrimSpace(visible) == "-1") {
			return nil, nil
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		// embedgpu.Run needs the installed bundle; nvidia-smi works before installation.
		return binaryprobe.Run(ctx, "nvidia-smi", []string{"--query-gpu=index,memory.total,memory.free,compute_cap,driver_version", "--format=csv,noheader,nounits"})
	}, func() (uint64, uint64, bool) {
		if ctx.Err() != nil {
			return 0, 0, false
		}
		total, free, ok := availableMemory()
		return total, free, ok && ctx.Err() == nil
	}, current)
}

func recommend(goos, goarch string, smi func() ([]byte, error), memory func() (uint64, uint64, bool), current string) (TextInfo, error) {
	fallback, ok := TextInfoFor(current)
	if !ok {
		return TextInfo{}, fmt.Errorf("unknown text model %q", current)
	}
	qualifies := false
	switch {
	case goos == "darwin" && goarch == "arm64":
		total, available, ok := memory()
		qualifies = ok && total >= 16<<30 && available >= GPUDefaultMemoryBytes && fasterThanCPU(HardwareM4)
	case goos == "linux" || goos == "windows":
		output, err := smi()
		if err != nil || strings.TrimSpace(string(output)) == "" {
			break
		}
		qualifies = true
		// nvidia-smi uses PCI bus order, not CUDA ordinal 0, so every GPU must qualify.
		for line := range strings.SplitSeq(strings.TrimSpace(string(output)), "\n") {
			fields := strings.Split(line, ",")
			if len(fields) != 5 {
				qualifies = false
				break
			}
			for i := range fields {
				fields[i] = strings.TrimSpace(fields[i])
			}
			_, indexErr := strconv.ParseUint(fields[0], 10, 32)
			total, totalErr := strconv.ParseUint(fields[1], 10, 64)
			free, freeErr := strconv.ParseUint(fields[2], 10, 64)
			report := embedgpu.Report{GOOS: goos, GOARCH: goarch, NVIDIA: embedgpu.NVIDIA{Driver: fields[4], Devices: []embedgpu.Device{{Index: 0, CC: fields[3]}}}}
			validDriver := fields[4] != ""
			for part := range strings.SplitSeq(fields[4], ".") {
				if _, err := strconv.ParseUint(part, 10, 32); err != nil {
					validDriver = false
				}
			}
			hardware := HardwareT600
			// Conservatively approximate the measured 4 GB T600 and 16 GB A4000;
			// fast 6 GB cards still get Granite.
			if total >= 7500 {
				hardware = HardwareA4000
			}
			if !validDriver || indexErr != nil || totalErr != nil || freeErr != nil || free < GPUDefaultMemoryBytes/(1<<20) || !embedassets.SupportsLlamaCUDAByDriver(report) || !fasterThanCPU(hardware) {
				qualifies = false
				break
			}
		}
	}
	if qualifies {
		info, _ := TextInfoFor(GPUDefaultModel)
		return info, nil
	}
	return fallback, nil
}

func fasterThanCPU(hardware string) bool {
	var cpu, gpu time.Duration
	for _, model := range TextModels() {
		for _, timing := range model.IndexTimes {
			if model.Name == CPUDefaultModel && timing.Hardware == HardwareCPU {
				cpu = timing.Duration
			}
			if model.Name == GPUDefaultModel && timing.Hardware == hardware {
				gpu = timing.Duration
			}
		}
	}
	return cpu > 0 && gpu > 0 && gpu <= cpu
}
