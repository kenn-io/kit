//go:build !darwin && !windows

package processtree

// groupExited reports false: only macOS refuses to signal a group because all
// of its processes have exited, so any other refusal stands.
func groupExited(int) bool { return false }
