//go:build !linux && !(darwin && arm64) && !(windows && amd64)

package embedserver

import "errors"

var errLlamaUnavailable = errors.New("llama.cpp unavailable")

func llamaGPUAvailable(string) bool { return false }

func openLlamaTextRuntime(_, _ string) (textRuntime, error) {
	return nil, errLlamaUnavailable
}

func openLlamaCUDATextRuntime(_, _, _ string) (textRuntime, error) {
	return nil, errLlamaUnavailable
}
