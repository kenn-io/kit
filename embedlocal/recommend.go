package embedlocal

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/shirou/gopsutil/v4/mem"
	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/kit/embedlocal/embedgpu"
	"go.kenn.io/kit/internal/binaryprobe"
)

// RecommendedTextModel advises a model for a first turn-on. Probe failures
// return the current model, caller cancellation returns ctx.Err(), and an
// unknown current model returns an error.
func RecommendedTextModel(ctx context.Context, current string) (TextInfo, error) {
	info, err := recommend(runtime.GOOS, runtime.GOARCH, nvidiaSMI(ctx), availableMemory, current)
	if err := ctx.Err(); err != nil {
		return TextInfo{}, err
	}
	return info, err
}

// RecommendedOCRModel selects GLM-OCR on Apple silicon or a visible NVIDIA
// card. Otherwise, including when probing fails, it selects the tiny CPU reader.
func RecommendedOCRModel(ctx context.Context) (string, error) {
	model := recommendOCR(runtime.GOOS, runtime.GOARCH, nvidiaSMI(ctx))
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return model, nil
}

func recommendOCR(goos, goarch string, smi func() ([]byte, error)) string {
	switch {
	case goos == "darwin" && goarch == "arm64":
		return OCRModel
	case goos == "linux" || goos == "windows":
		output, err := smi()
		if err == nil {
			for row := range strings.SplitSeq(string(output), "\n") {
				index, _, ok := strings.Cut(row, ",")
				if _, err := strconv.ParseUint(strings.TrimSpace(index), 10, 32); ok && err == nil {
					return OCRModel
				}
			}
		}
	}
	return TinyOCRModel
}

func nvidiaSMI(ctx context.Context) func() ([]byte, error) {
	return func() ([]byte, error) {
		if visible, set := os.LookupEnv("CUDA_VISIBLE_DEVICES"); set && (strings.TrimSpace(visible) == "" || strings.TrimSpace(visible) == "-1") {
			return nil, nil
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		// embedgpu.Run needs the installed bundle; nvidia-smi works before installation.
		return binaryprobe.Run(ctx, "nvidia-smi", []string{"--query-gpu=index,memory.total,memory.free,compute_cap,driver_version", "--format=csv,noheader,nounits"})
	}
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
			hardware := HardwareT600
			// Conservatively approximate the measured 4 GB T600 and 16 GB A4000;
			// fast 6 GB cards still get Granite.
			if total >= 7500 {
				hardware = HardwareA4000
			}
			if indexErr != nil || totalErr != nil || freeErr != nil || free < GPUDefaultMemoryBytes/(1<<20) || !embedassets.SupportsLlamaCUDAByDriver(report) || !fasterThanCPU(hardware) {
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

func availableMemory() (uint64, uint64, bool) {
	m, err := mem.VirtualMemory()
	if err != nil {
		return 0, 0, false
	}
	return m.Total, m.Available, true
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
