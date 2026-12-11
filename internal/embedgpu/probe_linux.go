//go:build linux

package embedgpu

import (
	"context"
	"fmt"
	"os"
	"strconv"

	"github.com/ebitengine/purego"
)

// Probe enumerates Linux GPU vendors and CUDA devices without loading ONNX
// Runtime or any model. The caller runs this in a short-lived child process.
func Probe(ctx context.Context) Report {
	vendors := readDRMVendors("/sys/class/drm")
	procVersion, _ := os.ReadFile("/proc/version")
	_, dxgErr := os.Stat("/dev/dxg")
	n := NVIDIA{
		WSL:     detectWSL(string(procVersion), dxgErr == nil),
		Devices: []Device{},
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
	if code := cuInit(0); code != 0 {
		n.Error = fmt.Sprintf("cuInit: CUDA error %d", code)
		return newReport(n, vendors)
	}
	var version, count int32
	if code := cuDriverGetVersion(&version); code != 0 {
		n.Error = fmt.Sprintf("cuDriverGetVersion: CUDA error %d", code)
		return newReport(n, vendors)
	}
	n.CUDADriver = int(version)
	n.Driver = linuxDriverVersion()
	if code := cuDeviceGetCount(&count); code != 0 {
		n.Error = fmt.Sprintf("cuDeviceGetCount: CUDA error %d", code)
		return newReport(n, vendors)
	}
	for index := range count {
		if err := ctx.Err(); err != nil {
			n.Error = err.Error()
			break
		}
		var dev int32
		if code := cuDeviceGet(&dev, index); code != 0 {
			n.Error = fmt.Sprintf("cuDeviceGet: CUDA error %d", code)
			continue
		}
		var major, minor int32
		if code := cuDeviceGetAttr(&major, 75, dev); code != 0 {
			n.Error = fmt.Sprintf("cuDeviceGetAttribute(major): CUDA error %d", code)
			continue
		}
		if code := cuDeviceGetAttr(&minor, 76, dev); code != 0 {
			n.Error = fmt.Sprintf("cuDeviceGetAttribute(minor): CUDA error %d", code)
			continue
		}
		var name [256]byte
		if code := cuDeviceGetName(&name[0], int32(len(name)), dev); code != 0 {
			n.Error = fmt.Sprintf("cuDeviceGetName: CUDA error %d", code)
			continue
		}
		var memory uintptr
		if code := cuDeviceTotalMem(&memory, dev); code != 0 {
			n.Error = fmt.Sprintf("cuDeviceTotalMem_v2: CUDA error %d", code)
			continue
		}
		var uuid [16]byte
		if code := cuDeviceGetUUID(&uuid[0], dev); code != 0 {
			n.Error = fmt.Sprintf("cuDeviceGetUuid: CUDA error %d", code)
			continue
		}
		n.Devices = append(n.Devices, Device{
			Index:       int(index),
			Name:        cBytesToString(name[:]),
			CC:          strconv.Itoa(int(major)) + "." + strconv.Itoa(int(minor)),
			UUID:        fmt.Sprintf("GPU-%x-%x-%x-%x-%x", uuid[:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:]),
			MemoryBytes: uint64(memory),
		})
	}
	return newReport(n, vendors)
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
