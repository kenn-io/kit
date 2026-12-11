//go:build linux || darwin

package embedserver

import (
	"context"
	"errors"
	"unsafe"

	"github.com/ebitengine/purego"
)

type ortPlatform struct{}

const ortAPIVersion = 23

func (o *ort) closePlatform() error { return nil }

func (o *ort) placement() string { return "CPUExecutionProvider" }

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

func prepareCUDAWorker(_ string) error {
	return errors.New("CUDA workers are not available on this platform")
}
func (o *ort) platformAssignment() string { return "" }

func (o *ort) createPlatformSession(_ context.Context, _ unsafe.Pointer, path unsafe.Pointer, options uintptr, _, _ string, _ bool) error {
	return o.check(o.createSession(o.env, path, options, &o.session))
}
