package embedserver

import (
	"crypto/rand"
	"errors"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/windows"
)

const nativeTensorBytes = 8 << 20

type nativeTensorBuffer struct {
	handle  windows.Handle
	address unsafe.Pointer
	name    string
}

func createNativeTensorBuffer() (*nativeTensorBuffer, error) {
	name := "Local\\kennembed-" + rand.Text()
	wide, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFileMapping(windows.InvalidHandle, nil, windows.PAGE_READWRITE, 0, nativeTensorBytes, wide)
	if err != nil {
		return nil, err
	}
	return mapNativeTensorBuffer(handle, name)
}

func openNativeTensorBuffer(name string) (*nativeTensorBuffer, error) {
	wide, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	open := windows.NewLazySystemDLL("kernel32.dll").NewProc("OpenFileMappingW")
	handle, _, callErr := open.Call(windows.FILE_MAP_READ|windows.FILE_MAP_WRITE, 0, uintptr(unsafe.Pointer(wide)))
	if handle == 0 {
		return nil, callErr
	}
	return mapNativeTensorBuffer(windows.Handle(handle), name)
}

func mapNativeTensorBuffer(handle windows.Handle, name string) (*nativeTensorBuffer, error) {
	procedure := windows.NewLazySystemDLL("kernel32.dll").NewProc("MapViewOfFile")
	if err := procedure.Find(); err != nil {
		_ = windows.CloseHandle(handle)
		return nil, err
	}
	// Receive a native pointer directly: turning an integer stored across Go
	// calls back into a pointer loses the provenance checked by vet/checkptr.
	var mapView func(windows.Handle, uint32, uint32, uint32, uintptr) unsafe.Pointer
	purego.RegisterFunc(&mapView, procedure.Addr())
	address := mapView(handle, windows.FILE_MAP_READ|windows.FILE_MAP_WRITE, 0, 0, nativeTensorBytes)
	if address == nil {
		_ = windows.CloseHandle(handle)
		return nil, errors.New("MapViewOfFile failed for native tensor buffer")
	}
	return &nativeTensorBuffer{handle: handle, address: address, name: name}, nil
}

func (b *nativeTensorBuffer) floats(length int) ([]float32, error) {
	if length < 0 || length > nativeTensorBytes/4 {
		return nil, errors.New("native tensor exceeds shared buffer")
	}
	return unsafe.Slice((*float32)(b.address), length), nil
}

func (b *nativeTensorBuffer) Close() error {
	return errors.Join(windows.UnmapViewOfFile(uintptr(b.address)), windows.CloseHandle(b.handle))
}
