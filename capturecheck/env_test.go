package capturecheck_test

import (
	"runtime"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kit/capturecheck"
)

func TestApplyEnvBuildsATUIEnvironment(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"TERM=dumb",
		"NO_COLOR=1",
		"HOME=/home/user-a",
		"LANG=en_US.UTF-8",
		"TZ_EXTRA=kept",
		"FORCE_COLOR=3",
		"COLORTERM=",
	}
	original := slices.Clone(base)

	got := capturecheck.ApplyEnv(base, capturecheck.TUIEnv(), capturecheck.TUIUnsetVars()...)

	assert.Equal(t, []string{
		"PATH=/usr/bin",
		"HOME=/home/user-a",
		"TZ_EXTRA=kept",
		"TZ=UTC",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"PYTHONDONTWRITEBYTECODE=1",
		"TERM=xterm-256color",
		"COLORTERM=truecolor",
	}, got)
	assert.Equal(t, original, base, "ApplyEnv must not modify base")
}

func TestApplyEnvUnsetsOnlyNamedVariables(t *testing.T) {
	got := capturecheck.ApplyEnv(
		[]string{"CLICOLOR=1", "CLICOLOR_FORCE=1", "BARE", "KEEP=a=b"},
		nil,
		"CLICOLOR", "BARE",
	)
	assert.Equal(t, []string{"CLICOLOR_FORCE=1", "KEEP=a=b"}, got)
}

func TestApplyEnvNameCase(t *testing.T) {
	got := capturecheck.ApplyEnv([]string{"Path=C:\\bin", "no_color=1"}, []string{"PATH=C:\\tools"}, "NO_COLOR")
	if runtime.GOOS == "windows" {
		assert.Equal(t, []string{"PATH=C:\\tools"}, got)
		return
	}
	assert.Equal(t, []string{"Path=C:\\bin", "no_color=1", "PATH=C:\\tools"}, got)
}
