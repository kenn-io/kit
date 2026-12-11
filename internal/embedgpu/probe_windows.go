package embedgpu

import (
	"context"
	"fmt"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Probe enumerates CUDA devices without loading ORT or a model. The caller runs
// this in a disposable process with a timeout: driver calls cannot be canceled.
func Probe(ctx context.Context) Report {
	n := NVIDIA{Devices: []Device{}}
	if err := ctx.Err(); err != nil {
		n.Error = err.Error()
		return report(n)
	}
	driver := cudaDriver{windows.NewLazySystemDLL("nvcuda.dll")}
	if err := driver.call("cuInit", 0); err != nil {
		n.Error = err.Error()
		return report(n)
	}
	var version, count int32
	if err := driver.call("cuDriverGetVersion", uintptr(unsafe.Pointer(&version))); err != nil {
		n.Error = err.Error()
		return report(n)
	}
	n.CUDADriver = int(version)
	n.Driver = driverVersion()
	if err := driver.call("cuDeviceGetCount", uintptr(unsafe.Pointer(&count))); err != nil {
		n.Error = err.Error()
		return report(n)
	}
	for index := range count {
		if err := ctx.Err(); err != nil {
			n.Error = err.Error()
			break
		}
		var device int32
		if err := driver.call("cuDeviceGet", uintptr(unsafe.Pointer(&device)), uintptr(index)); err != nil {
			n.Error = err.Error()
			continue
		}
		var name [256]byte
		var uuid [16]byte
		var memory uintptr
		var major, minor, tcc int32
		var err error
		for _, request := range []struct {
			attribute uintptr
			value     *int32
		}{{75, &major}, {76, &minor}, {35, &tcc}} {
			if err = driver.call("cuDeviceGetAttribute", uintptr(unsafe.Pointer(request.value)), request.attribute, uintptr(device)); err != nil {
				break
			}
		}
		if err == nil {
			err = driver.call("cuDeviceGetName", uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)), uintptr(device))
		}
		if err == nil {
			err = driver.call("cuDeviceTotalMem_v2", uintptr(unsafe.Pointer(&memory)), uintptr(device))
		}
		if err == nil {
			err = driver.call("cuDeviceGetUuid", uintptr(unsafe.Pointer(&uuid[0])), uintptr(device))
		}
		if err != nil {
			n.Error = err.Error()
			continue
		}
		n.Devices = append(n.Devices, Device{
			Index: int(index), Name: windows.ByteSliceToString(name[:]),
			CC:          strconv.Itoa(int(major)) + "." + strconv.Itoa(int(minor)),
			UUID:        fmt.Sprintf("GPU-%x-%x-%x-%x-%x", uuid[:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:]),
			MemoryBytes: uint64(memory), TCC: tcc != 0,
		})
	}
	return report(n)
}

type cudaDriver struct{ library *windows.LazyDLL }

//go:uintptrescapes
func (d cudaDriver) call(name string, args ...uintptr) error {
	p := d.library.NewProc(name)
	if err := p.Find(); err != nil {
		return err
	}
	code, _, _ := p.Call(args...)
	if code != 0 {
		return fmt.Errorf("%s: CUDA error %d", name, code)
	}
	return nil
}

func driverVersion() string {
	nvml := windows.NewLazySystemDLL("nvml.dll")
	init, shutdown, version := nvml.NewProc("nvmlInit_v2"), nvml.NewProc("nvmlShutdown"), nvml.NewProc("nvmlSystemGetDriverVersion")
	if init.Find() != nil || shutdown.Find() != nil || version.Find() != nil {
		return ""
	}
	code, _, _ := init.Call()
	if code != 0 {
		return ""
	}
	defer func() { _, _, _ = shutdown.Call() }()
	var value [96]byte
	code, _, _ = version.Call(uintptr(unsafe.Pointer(&value[0])), uintptr(len(value)))
	if code != 0 {
		return ""
	}
	return windows.ByteSliceToString(value[:])
}
