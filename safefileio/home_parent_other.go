//go:build unix && !linux

package safefileio

func hiddenHomeParents() func(string, uint32) bool {
	return func(string, uint32) bool { return false }
}
