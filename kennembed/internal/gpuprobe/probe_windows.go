//go:build windows

package gpuprobe

import (
	"context"
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"

	"go.kenn.io/kit/internal/embedgpu"
)

// Probe enumerates Windows GPU vendors and CUDA devices without loading ONNX
// Runtime or a model. The caller runs this in a disposable process with a
// timeout: driver calls cannot be canceled.
func Probe(ctx context.Context) embedgpu.Report {
	vendors := dxgiVendors()
	driver := cudaDriver{windows.NewLazySystemDLL("nvcuda.dll")}
	api := cudaAPI{
		init: func() error {
			return driver.call("cuInit", 0)
		},
		driverGetVersion: func() (int, error) {
			var version int32
			if err := driver.call("cuDriverGetVersion", uintptr(unsafe.Pointer(&version))); err != nil {
				return 0, err
			}
			return int(version), nil
		},
		driverVersion: driverVersion,
		deviceGetCount: func() (int, error) {
			var count int32
			if err := driver.call("cuDeviceGetCount", uintptr(unsafe.Pointer(&count))); err != nil {
				return 0, err
			}
			return int(count), nil
		},
		deviceGet: func(index int) (int32, error) {
			var device int32
			if err := driver.call("cuDeviceGet", uintptr(unsafe.Pointer(&device)), uintptr(index)); err != nil {
				return 0, err
			}
			return device, nil
		},
		deviceGetAttr: func(attr, dev int32) (int32, error) {
			var value int32
			if err := driver.call("cuDeviceGetAttribute", uintptr(unsafe.Pointer(&value)), uintptr(attr), uintptr(dev)); err != nil {
				return 0, err
			}
			return value, nil
		},
		deviceGetName: func(dev int32) (string, error) {
			var name [256]byte
			if err := driver.call("cuDeviceGetName", uintptr(unsafe.Pointer(&name[0])), uintptr(len(name)), uintptr(dev)); err != nil {
				return "", err
			}
			return windows.ByteSliceToString(name[:]), nil
		},
		deviceTotalMem: func(dev int32) (uint64, error) {
			var memory uintptr
			if err := driver.call("cuDeviceTotalMem_v2", uintptr(unsafe.Pointer(&memory)), uintptr(dev)); err != nil {
				return 0, err
			}
			return uint64(memory), nil
		},
		deviceGetUUID: func(dev int32) ([16]byte, error) {
			var uuid [16]byte
			if err := driver.call("cuDeviceGetUuid", uintptr(unsafe.Pointer(&uuid[0])), uintptr(dev)); err != nil {
				return [16]byte{}, err
			}
			return uuid, nil
		},
		queryTCC: true,
	}
	return newReport(probeNVIDIA(ctx, false, api), vendors)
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

type dxgiAdapterDesc1 struct {
	description                         [128]uint16
	vendor, device, subsystem, revision uint32
	videoMemory, systemMemory, shared   uintptr
	luid                                windows.LUID
	flags                               uint32
}

type dxgiObject struct{ vtable *[30]uintptr }

//go:uintptrescapes
func comCall(object *dxgiObject, method int, args ...uintptr) uintptr {
	if object == nil || object.vtable == nil {
		return 0x80004003 // E_POINTER
	}
	result, _, _ := syscall.SyscallN(object.vtable[method], append([]uintptr{uintptr(unsafe.Pointer(object))}, args...)...)
	return result
}

func dxgiVendors() []embedgpu.Vendor {
	// IDXGIFactory1 GUID from dxgi.h.
	factoryID := windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
	create := windows.NewLazySystemDLL("dxgi.dll").NewProc("CreateDXGIFactory1")
	if create.Find() != nil {
		return nil
	}
	var factory *dxgiObject
	hr, _, _ := create.Call(uintptr(unsafe.Pointer(&factoryID)), uintptr(unsafe.Pointer(&factory)))
	if int32(hr) < 0 || factory == nil {
		return nil
	}
	defer comCall(factory, 2)
	var vendors []embedgpu.Vendor
	for i := 0; ; i++ {
		var adapter *dxgiObject
		hr := comCall(factory, 12, uintptr(i), uintptr(unsafe.Pointer(&adapter))) // EnumAdapters1
		if uint32(hr) == 0x887a0002 || int32(hr) < 0 || adapter == nil {          // DXGI_ERROR_NOT_FOUND
			break
		}
		var desc dxgiAdapterDesc1
		hr = comCall(adapter, 10, uintptr(unsafe.Pointer(&desc))) // GetDesc1
		comCall(adapter, 2)
		if int32(hr) < 0 || desc.flags&2 != 0 { // skip DXGI_ADAPTER_FLAG_SOFTWARE
			continue
		}
		vendors = append(vendors, embedgpu.Vendor{
			VendorID: desc.vendor,
			Name:     windows.UTF16ToString(desc.description[:]),
		})
	}
	return vendors
}
