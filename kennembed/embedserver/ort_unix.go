//go:build linux || darwin

package embedserver

import (
	"runtime"
	"unsafe"

	"github.com/ebitengine/purego"
)

// The loader's error is thread-local; keep each call and its error lookup on the same OS thread.
func openLibrary(path string) (uintptr, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
}

func openLibraryGlobal(path string) (uintptr, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
}

func openSystemLibrary(name string) (uintptr, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_LOCAL)
}

func closeLibrary(h uintptr) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return purego.Dlclose(h)
}

func librarySymbol(h uintptr, name string) (uintptr, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return purego.Dlsym(h, name)
}

func pinLibrary(_ unsafe.Pointer) error { return nil }

func modelPath(path string) (unsafe.Pointer, any, error) {
	b := append([]byte(path), 0)
	return unsafe.Pointer(&b[0]), b, nil
}
