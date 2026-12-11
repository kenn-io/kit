//go:build darwin

package embedserver

import (
	"fmt"
	"os"
	"path/filepath"
)

// Face model compute units. CoreML's Neural Engine runs YuNet fastest but
// rejects AuraFace's unbounded batch dimension, which the GPU accepts.
const (
	detectorUnits   = "ALL"
	recognizerUnits = "CPUAndGPU"
)

// openFace runs a face model through CoreML, falling back to the CPU only when
// CoreML cannot load it. Compiling takes about 1.5 seconds per load, so no
// compiled model is cached on disk.
func openFace(library, model, units string) (*ort, error) {
	o, err := openORTWith(library, model, &provider{name: "CoreML", options: [][2]string{
		{"ModelFormat", "MLProgram"},
		{"MLComputeUnits", units},
	}})
	if err == nil {
		return o, nil
	}
	fmt.Fprintf(os.Stderr, "CoreML is unavailable, running %s on the CPU: %v\n", filepath.Base(model), err)
	return openORT(library, model)
}
