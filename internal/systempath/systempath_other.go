//go:build !windows

package systempath

// Read returns no additional PATH entries on non-Windows systems.
var Read = func() (string, error) { return "", nil }
