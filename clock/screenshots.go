//go:build screenshots

package clock

import (
	"os"
	"strings"
)

// ScreenshotsEnabled reports whether the binary was built with the screenshots
// build tag, which lets FromScreenshotsEnv read a fixed time.
const ScreenshotsEnabled = true

// FromScreenshotsEnv returns a Fixed clock at the RFC 3339 time in the
// environment variable envVar, ignoring surrounding white space, or System
// when the variable is unset or blank. A value ParseFixed rejects is an error.
//
// This variant is compiled only under the screenshots build tag. Other builds
// always return System and never read the environment.
func FromScreenshotsEnv(envVar string) (Clock, error) {
	raw := strings.TrimSpace(os.Getenv(envVar))
	if raw == "" {
		return System(), nil
	}
	return ParseFixed(raw)
}
