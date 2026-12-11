package embedserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedgpu"
)

const gpuProbeTimeout = 10 * time.Second

// probeHostGPU obtains host GPU facts without calling native GPU drivers
// synchronously in-process. On Linux and Windows it runs the kennembed binary
// with --probe-gpu in a bounded disposable subprocess so a stalled driver call
// cannot hang startup or block cancellation. A probe failure or timeout
// degrades to an empty NVIDIA report so CPU and other eligible backends keep
// working; caller cancellation aborts startup.
func probeHostGPU(ctx context.Context, library string) (embedgpu.Report, error) {
	if err := ctx.Err(); err != nil {
		return embedgpu.Report{}, err
	}
	if runtime.GOOS != "linux" && runtime.GOOS != "windows" {
		return fallbackProbeReport(nil), nil
	}
	exe := probeExecutable(library)
	if exe == "" {
		return fallbackProbeReport(errors.New("kennembed executable unavailable for GPU probe")), nil
	}
	return runProbeSubprocess(ctx, exe, []string{"--probe-gpu"}, gpuProbeTimeout)
}

func probeExecutable(library string) string {
	candidate := filepath.Join(filepath.Dir(library), embedassets.ExecutableName())
	if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && (runtime.GOOS == "windows" || info.Mode().Perm()&0o111 != 0) {
		return candidate
	}
	if self, err := os.Executable(); err == nil && filepath.Base(self) == embedassets.ExecutableName() {
		return self
	}
	return ""
}

func runProbeSubprocess(ctx context.Context, exe string, args []string, timeout time.Duration) (embedgpu.Report, error) {
	if err := ctx.Err(); err != nil {
		return embedgpu.Report{}, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := consolewindow.CommandContext(probeCtx, exe, args...)
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return embedgpu.Report{}, ctx.Err()
		}
		return fallbackProbeReport(err), nil
	}
	var report embedgpu.Report
	if err := json.Unmarshal(out, &report); err != nil {
		return fallbackProbeReport(err), nil
	}
	if report.Schema != embedgpu.Schema || report.GOOS != runtime.GOOS || report.GOARCH != runtime.GOARCH {
		return fallbackProbeReport(errors.New("GPU probe platform or schema mismatch")), nil
	}
	if report.NVIDIA.Devices == nil {
		report.NVIDIA.Devices = []embedgpu.Device{}
	}
	return report, nil
}

func fallbackProbeReport(err error) embedgpu.Report {
	var msg string
	if err != nil {
		msg = err.Error()
	}
	return embedgpu.Report{
		Schema: embedgpu.Schema,
		GOOS:   runtime.GOOS,
		GOARCH: runtime.GOARCH,
		NVIDIA: embedgpu.NVIDIA{
			Devices: []embedgpu.Device{},
			Error:   msg,
		},
	}
}
