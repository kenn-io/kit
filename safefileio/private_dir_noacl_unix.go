//go:build unix && !darwin

package safefileio

import "os"

// validateDirAccess has nothing to add here: the group bits of the mode also
// limit the entries of a POSIX access list.
func validateDirAccess(string) error { return nil }

func validateOpenDirAccess(*os.File) error { return nil }
