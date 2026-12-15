package systempath

import "testing"

// ReadOverride overrides the system reader in tests.
var ReadOverride func() (string, error)

// Read returns the current user's system PATH.
func Read() (string, error) {
	if ReadOverride != nil {
		return ReadOverride()
	}
	return read()
}

// AutomaticRefreshEnabled keeps test processes isolated from the host PATH.
func AutomaticRefreshEnabled() bool {
	return !testing.Testing() || ReadOverride != nil
}
