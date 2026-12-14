//go:build linux

package gpuprobe

import (
	"context"
	"fmt"
	"os"

	"github.com/ebitengine/purego"

	"go.kenn.io/kit/internal/embedgpu"
)

// Probe enumerates Linux GPU vendors and CUDA devices without loading ONNX
// Runtime or any model. The caller runs this in a short-lived child process.
func Probe(ctx context.Context) embedgpu.Report {
	vendors := readDRMVendors("/sys/class/drm")
	procVersion, _ := os.ReadFile("/proc/version")
	_, dxgErr := os.Stat("/dev/dxg")
	wsl := detectWSL(string(procVersion), dxgErr == nil)
	n := embedgpu.NVIDIA{
		WSL:     wsl,
		Devices: []embedgpu.Device{},
	}
	if err := ctx.Err(); err != nil {
		n.Error = err.Error()
		return newReport(n, vendors)
	}
	lib, err := purego.Dlopen("libcuda.so.1", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		n.Error = err.Error()
		return newReport(n, vendors)
	}
	// Do not dlclose libcuda.so.1 in the short-lived probe process: unloading
	// CUDA drivers can crash on exit.
	var (
		cuInit             func(uint32) int32
		cuDriverGetVersion func(*int32) int32
		cuDeviceGetCount   func(*int32) int32
		cuDeviceGet        func(*int32, int32) int32
		cuDeviceGetAttr    func(*int32, int32, int32) int32
		cuDeviceGetName    func(*byte, int32, int32) int32
		cuDeviceTotalMem   func(*uintptr, int32) int32
		cuDeviceGetUUID    func(*byte, int32) int32
	)
	for _, sym := range []struct {
		fn   any
		name string
	}{
		{&cuInit, "cuInit"},
		{&cuDriverGetVersion, "cuDriverGetVersion"},
		{&cuDeviceGetCount, "cuDeviceGetCount"},
		{&cuDeviceGet, "cuDeviceGet"},
		{&cuDeviceGetAttr, "cuDeviceGetAttribute"},
		{&cuDeviceGetName, "cuDeviceGetName"},
		{&cuDeviceTotalMem, "cuDeviceTotalMem_v2"},
		{&cuDeviceGetUUID, "cuDeviceGetUuid"},
	} {
		addr, err := purego.Dlsym(lib, sym.name)
		if err != nil {
			n.Error = err.Error()
			return newReport(n, vendors)
		}
		purego.RegisterFunc(sym.fn, addr)
	}
	api := cudaAPI{
		init: func() error {
			if code := cuInit(0); code != 0 {
				return fmt.Errorf("cuInit: CUDA error %d", code)
			}
			return nil
		},
		driverGetVersion: func() (int, error) {
			var version int32
			if code := cuDriverGetVersion(&version); code != 0 {
				return 0, fmt.Errorf("cuDriverGetVersion: CUDA error %d", code)
			}
			return int(version), nil
		},
		driverVersion: linuxDriverVersion,
		deviceGetCount: func() (int, error) {
			var count int32
			if code := cuDeviceGetCount(&count); code != 0 {
				return 0, fmt.Errorf("cuDeviceGetCount: CUDA error %d", code)
			}
			return int(count), nil
		},
		deviceGet: func(index int) (int32, error) {
			var dev int32
			if code := cuDeviceGet(&dev, int32(index)); code != 0 {
				return 0, fmt.Errorf("cuDeviceGet: CUDA error %d", code)
			}
			return dev, nil
		},
		deviceGetAttr: func(attr, dev int32) (int32, error) {
			var value int32
			if code := cuDeviceGetAttr(&value, attr, dev); code != 0 {
				return 0, fmt.Errorf("cuDeviceGetAttribute(%d): CUDA error %d", attr, code)
			}
			return value, nil
		},
		deviceGetName: func(dev int32) (string, error) {
			var name [256]byte
			if code := cuDeviceGetName(&name[0], int32(len(name)), dev); code != 0 {
				return "", fmt.Errorf("cuDeviceGetName: CUDA error %d", code)
			}
			return cBytesToString(name[:]), nil
		},
		deviceTotalMem: func(dev int32) (uint64, error) {
			var memory uintptr
			if code := cuDeviceTotalMem(&memory, dev); code != 0 {
				return 0, fmt.Errorf("cuDeviceTotalMem_v2: CUDA error %d", code)
			}
			return uint64(memory), nil
		},
		deviceGetUUID: func(dev int32) ([16]byte, error) {
			var uuid [16]byte
			if code := cuDeviceGetUUID(&uuid[0], dev); code != 0 {
				return [16]byte{}, fmt.Errorf("cuDeviceGetUuid: CUDA error %d", code)
			}
			return uuid, nil
		},
	}
	return newReport(probeNVIDIA(ctx, wsl, api), vendors)
}

func linuxDriverVersion() string {
	if v := nvmlDriverVersion(); v != "" {
		return v
	}
	raw, err := os.ReadFile("/proc/driver/nvidia/version")
	if err != nil {
		return ""
	}
	return parseNvidiaProcVersion(string(raw))
}

func nvmlDriverVersion() string {
	lib, err := purego.Dlopen("libnvidia-ml.so.1", purego.RTLD_NOW|purego.RTLD_LOCAL)
	if err != nil {
		return ""
	}
	var (
		init     func() int32
		shutdown func() int32
		version  func(*byte, uint32) int32
	)
	for _, sym := range []struct {
		fn   any
		name string
	}{
		{&init, "nvmlInit_v2"},
		{&shutdown, "nvmlShutdown"},
		{&version, "nvmlSystemGetDriverVersion"},
	} {
		addr, err := purego.Dlsym(lib, sym.name)
		if err != nil {
			return ""
		}
		purego.RegisterFunc(sym.fn, addr)
	}
	if init() != 0 {
		return ""
	}
	defer shutdown()
	var buf [96]byte
	if version(&buf[0], uint32(len(buf))) != 0 {
		return ""
	}
	return cBytesToString(buf[:])
}

func cBytesToString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
