//go:build !windows && !linux

package embedgpu

import "context"

// Probe returns host platform metadata without loading any native GPU driver.
func Probe(_ context.Context) Report {
	return newReport(NVIDIA{Devices: []Device{}}, nil)
}
