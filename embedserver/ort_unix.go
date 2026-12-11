//go:build linux || darwin

package embedserver

import (
	"unsafe"

	"github.com/ebitengine/purego"
)

type ortPlatform struct{}

const ortAPIVersion = 23

func (o *ort) closePlatform() error { return nil }

func (o *ort) textRunOptions() uintptr { return 0 }

func (o *ort) textSession(ids []int) (uintptr, []int, error) {
	return o.session, ids, nil
}

func openLibrary(path string) (uintptr, error) {
	return purego.Dlopen(path, purego.RTLD_NOW|purego.RTLD_LOCAL)
}
func closeLibrary(h uintptr) error                          { return purego.Dlclose(h) }
func librarySymbol(h uintptr, name string) (uintptr, error) { return purego.Dlsym(h, name) }

func modelPath(path string) (unsafe.Pointer, error) {
	b := append([]byte(path), 0)
	return unsafe.Pointer(&b[0]), nil
}

func (o *ort) createPlatformSession(_ unsafe.Pointer, path unsafe.Pointer, options uintptr, _ string, _ bool) error {
	return o.check(o.createSession(o.env, path, options, &o.session))
}
