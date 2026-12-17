//go:build !screenshots

package clock

// ScreenshotsEnabled reports whether the binary was built with the screenshots
// build tag, which lets FromScreenshotsEnv read a fixed time.
const ScreenshotsEnabled = false

// FromScreenshotsEnv returns System. Builds without the screenshots build tag
// contain no clock override: this variant never reads envVar, so a release
// binary cannot be made to report a fixed time through its environment.
func FromScreenshotsEnv(envVar string) (Clock, error) {
	return System(), nil
}
