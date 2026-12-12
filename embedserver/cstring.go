//go:build linux || darwin

package embedserver

import "unsafe"

// cString copies a NUL-terminated C string. llama.cpp's log callback and the
// macOS CoreML profiling test are its only callers.
func cString(p *byte) string {
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}
