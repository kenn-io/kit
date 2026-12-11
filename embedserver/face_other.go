//go:build !darwin

package embedserver

const detectorUnits, recognizerUnits = "", ""

// openFace runs a face model on the CPU.
func openFace(library, model, _ string) (*ort, error) {
	return openORT(library, model)
}
