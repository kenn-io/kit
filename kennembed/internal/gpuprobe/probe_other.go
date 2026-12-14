//go:build !windows && !linux

package gpuprobe

import (
	"context"

	"go.kenn.io/kit/internal/embedgpu"
)

// Probe returns host platform metadata without loading any native GPU driver.
func Probe(_ context.Context) embedgpu.Report {
	return newReport(embedgpu.NVIDIA{Devices: []embedgpu.Device{}}, nil)
}
