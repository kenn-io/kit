//go:build screenshots

package clock

import (
	"fmt"
	"os"
	"strings"
)

// ScreenshotsEnabled reports whether the binary was built with the screenshots
// build tag, which lets FromScreenshotsEnv read a fixed time.
const ScreenshotsEnabled = true

// FromScreenshotsEnv returns a Fixed clock at the RFC 3339 time in the
// environment variable envVar, ignoring surrounding white space, or System
// when the variable is unset or blank. A value ParseFixed rejects is an error
// that names envVar.
//
// This variant is compiled only under the screenshots build tag. Other builds
// always return System and never read the environment.
func FromScreenshotsEnv(envVar string) (Clock, error) {
	raw := strings.TrimSpace(os.Getenv(envVar))
	if raw == "" {
		return System(), nil
	}
	t, err := parseFixed(raw)
	if err != nil {
		return nil, fmt.Errorf("clock: %s: %w", envVar, err)
	}
	return Fixed(t), nil
}
