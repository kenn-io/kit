//go:build unix && !linux

package safefileio

func hiddenHomeParent(string, uint32) bool { return false }
