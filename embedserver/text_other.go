//go:build !(darwin && arm64)

package embedserver

// openText runs the text model on the CPU.
func openText(library, model, _ string) (textRunner, error) {
	return openORT(library, model)
}
