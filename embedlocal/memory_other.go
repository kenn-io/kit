//go:build !darwin

package embedlocal

func availableMemory() (uint64, uint64, bool) { return 0, 0, false }
