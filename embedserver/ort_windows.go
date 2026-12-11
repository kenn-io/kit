//go:build windows

package embedserver

import (
	"path/filepath"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

func openLibrary(path string) (uintptr, error) {
	h, err := windows.LoadLibraryEx(path, 0, windows.LOAD_LIBRARY_SEARCH_DLL_LOAD_DIR|windows.LOAD_LIBRARY_SEARCH_DEFAULT_DIRS)
	return uintptr(h), err
}

func openLibraryGlobal(path string) (uintptr, error) {
	return openLibrary(path)
}

func openSystemLibrary(name string) (uintptr, error) {
	h, err := windows.LoadLibraryEx(name, 0, windows.LOAD_LIBRARY_SEARCH_SYSTEM32)
	return uintptr(h), err
}

func closeLibrary(h uintptr) error { return windows.FreeLibrary(windows.Handle(h)) }
func librarySymbol(h uintptr, name string) (uintptr, error) {
	return windows.GetProcAddress(windows.Handle(h), name)
}

func pinLibrary(addr unsafe.Pointer) error {
	var module windows.Handle
	return windows.GetModuleHandleEx(
		windows.GET_MODULE_HANDLE_EX_FLAG_PIN|windows.GET_MODULE_HANDLE_EX_FLAG_FROM_ADDRESS,
		(*uint16)(addr),
		&module,
	)
}

func modelPath(path string) (unsafe.Pointer, any, error) {
	b, err := windows.UTF16FromString(path)
	if err != nil {
		return nil, nil, err
	}
	return unsafe.Pointer(&b[0]), b, nil
}

var (
	dllDirMu sync.Mutex
	dllDir   string
)

// prepareLibraryDir configures DLL search for a CUDA pack directory so lazy
// cuDNN engine libraries resolve after ONNX Runtime's LoadLibraryEx returns.
func prepareLibraryDir(dir string) error {
	dir = filepath.Clean(dir)
	dllDirMu.Lock()
	defer dllDirMu.Unlock()
	if dllDir == dir {
		return nil
	}
	if err := windows.SetDllDirectory(dir); err != nil {
		return err
	}
	dllDir = dir
	return nil
}
