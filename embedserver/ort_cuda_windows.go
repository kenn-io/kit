package embedserver

import (
	"fmt"
	"path/filepath"
	"unsafe"

	"github.com/ebitengine/purego"
	"golang.org/x/sys/windows"
)

// This search policy is confined to the disposable CUDA worker. Parent DLL
// search and the base DirectML runtime remain unchanged. cuDNN opens some of
// its engine libraries lazily, after ORT's LoadLibraryEx has returned.
func prepareCUDAWorker(library string) error {
	return windows.SetDllDirectory(filepath.Dir(library))
}

func (o *ort) createCUDASession(table, path unsafe.Pointer, options uintptr, text bool) error {
	symbol, err := librarySymbol(o.library, "OrtSessionOptionsAppendExecutionProvider_CUDA")
	if err != nil {
		return err
	}
	var appendCUDA func(uintptr, int32) uintptr
	purego.RegisterFunc(&appendCUDA, symbol)
	if err := o.check(appendCUDA(options, int32(o.cudaDevice))); err != nil {
		return err
	}
	if err := o.check(o.setOptimization(options, 99)); err != nil {
		return err
	}
	if err := o.check(o.setIntraOp(options, 1)); err != nil {
		return err
	}
	api := unsafe.Slice((*uintptr)(table), 131)
	if o.cudaDiagnostics {
		var severity, verbosity func(uintptr, int32) uintptr
		purego.RegisterFunc(&severity, api[22])
		purego.RegisterFunc(&verbosity, api[21])
		if err := o.check(severity(options, 0)); err != nil {
			return err
		}
		if err := o.check(verbosity(options, 1)); err != nil {
			return err
		}
	}
	var addConfig func(uintptr, string, string) uintptr
	purego.RegisterFunc(&addConfig, api[130])
	for key, value := range map[string]string{
		"session.intra_op.allow_spinning": "0",
		"session.disable_cpu_ep_fallback": "1",
	} {
		if err := o.check(addConfig(options, key, value)); err != nil {
			return err
		}
	}
	if err := o.initializeGPU(table, path, options, "CUDAExecutionProvider", text); err != nil {
		return fmt.Errorf("initialize CUDA device %d: %w", o.cudaDevice, err)
	}
	return nil
}
