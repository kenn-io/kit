//go:build unix && !darwin

package safefileio

// validateDirAccess has nothing to add here: the group bits of the mode also
// limit the entries of a POSIX access list.
func validateDirAccess(string) error { return nil }
