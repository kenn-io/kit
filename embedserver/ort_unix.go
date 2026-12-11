//go:build linux || darwin

package embedserver

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

func openLibrary(path string) (uintptr, error) {
	return purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
}

func openLibraryGlobal(path string) (uintptr, error) {
	return purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_GLOBAL)
}

func openSystemLibrary(name string) (uintptr, error) {
	return purego.Dlopen(name, purego.RTLD_NOW|purego.RTLD_LOCAL)
}

func closeLibrary(h uintptr) error                          { return purego.Dlclose(h) }
func librarySymbol(h uintptr, name string) (uintptr, error) { return purego.Dlsym(h, name) }

func pinLibrary(_ unsafe.Pointer) error { return nil }

func modelPath(path string) (unsafe.Pointer, any, error) {
	b := append([]byte(path), 0)
	return unsafe.Pointer(&b[0]), b, nil
}

var (
	preloadedDirsMu sync.Mutex
	preloadedDirs   = map[string]bool{}
)

// prepareLibraryDir preloads conda-forge's GCC 15 C++ runtime on Linux before
// llama.cpp or ONNX Runtime loads, so the process binds one newer,
// backward-compatible libstdc++.so.6.
func prepareLibraryDir(dir string) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	dir = filepath.Clean(dir)
	preloadedDirsMu.Lock()
	defer preloadedDirsMu.Unlock()
	if preloadedDirs[dir] {
		return nil
	}
	for _, name := range []string{"libgcc_s.so.1", "libstdc++.so.6"} {
		candidate := filepath.Join(dir, name)
		if _, err := os.Stat(candidate); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if _, err := openLibraryGlobal(candidate); err != nil {
			return err
		}
	}
	preloadedDirs[dir] = true
	return nil
}
