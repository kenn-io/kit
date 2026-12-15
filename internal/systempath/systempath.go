package systempath

import "testing"

// TestRead overrides the system reader in tests.
var TestRead func() (string, error)

// Read returns the current user's system PATH.
func Read() (string, error) {
	if TestRead != nil {
		return TestRead()
	}
	return read()
}

// AutomaticRefreshEnabled keeps test processes isolated from the host PATH.
func AutomaticRefreshEnabled() bool {
	return !testing.Testing() || TestRead != nil
}
