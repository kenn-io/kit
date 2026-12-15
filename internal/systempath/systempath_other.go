//go:build !windows

package systempath

func read() (string, error) { return "", nil }
