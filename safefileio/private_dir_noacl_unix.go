//go:build unix && !darwin

package safefileio

// validateDirAccess has nothing to add here: in mode 0700, the empty group bits
// also mask the entries of a POSIX access list.
func validateDirAccess(string) error { return nil }
