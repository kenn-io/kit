//go:build linux || darwin

package embedserver

import "errors"

type nativeTensorBuffer struct{ name string }

func createNativeTensorBuffer() (*nativeTensorBuffer, error) {
	return nil, errors.New("native shared tensor buffer unavailable")
}

func openNativeTensorBuffer(_ string) (*nativeTensorBuffer, error) {
	return nil, errors.New("native shared tensor buffer unavailable")
}

func (b *nativeTensorBuffer) floats(_ int) ([]float32, error) {
	return nil, errors.New("native shared tensor buffer unavailable")
}
func (b *nativeTensorBuffer) Close() error { return nil }
