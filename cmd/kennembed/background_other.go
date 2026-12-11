//go:build !linux && !darwin && !windows

package main

// background leaves the priority unchanged on platforms kennembed has no bundle for.
func background() error {
	return nil
}
