//go:build !unix

package daemon

// validateSocketDir checks nothing here: on Windows, discovery validates the
// folder's access list.
func validateSocketDir(string) error { return nil }
