//go:build !darwin

package embedserver

import "io"

const detectorUnits, recognizerUnits = "", ""

// openFace runs a face model on the CPU.
func openFace(library, model, _ string, _ io.Writer) (*ort, error) {
	return openORT(library, model)
}
