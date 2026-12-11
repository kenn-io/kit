//go:build !windows

package embedgpu

import "context"

// Probe retains the platform's existing GPU path where NVIDIA packs are not
// integrated. Linux supplies its own driver probe when its pack support lands.
func Probe(_ context.Context) Report { return report(NVIDIA{Devices: []Device{}}) }
