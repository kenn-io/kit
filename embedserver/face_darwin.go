//go:build darwin

package embedserver

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
)

// Face model compute units. CoreML's Neural Engine runs YuNet fastest but
// rejects AuraFace's unbounded batch dimension, which the GPU accepts.
const (
	detectorUnits   = "ALL"
	recognizerUnits = "CPUAndGPU"
)

func coreML(units string) *provider {
	return &provider{name: "CoreML", options: [][2]string{
		{"ModelFormat", "MLProgram"},
		{"MLComputeUnits", units},
	}}
}

// openFace runs a face model through CoreML, falling back to the CPU only when
// CoreML cannot load it. Compiling takes about 1.5 seconds per load, so no
// compiled model is cached on disk.
func openFace(library, model, units string, log io.Writer) (*ort, error) {
	o, err := openORTWith(library, model, coreML(units))
	if err == nil {
		return o, nil
	}
	cpu, cpuErr := openORT(library, model)
	if cpuErr != nil {
		return nil, errors.Join(cpuErr, err)
	}
	if log != nil {
		// ONNX Runtime messages can span lines; keep the notice to one.
		reason := strings.Join(strings.Fields(err.Error()), " ")
		_, _ = fmt.Fprintf(log, "CoreML is unavailable, running %s on the CPU: %s\n", filepath.Base(model), reason)
	}
	return cpu, nil
}
