package capturecheck

import (
	"runtime"
	"strings"
)

// DeterministicEnv returns environment entries that pin the time zone and
// locale, keep Git from reading system configuration or prompting, and keep
// Python from writing bytecode caches into the captured tree.
func DeterministicEnv() []string {
	return []string{
		"TZ=UTC",
		"LANG=C.UTF-8",
		"LC_ALL=C.UTF-8",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"PYTHONDONTWRITEBYTECODE=1",
	}
}

// TUIEnv returns DeterministicEnv plus a 256-color terminal with 24-bit color,
// so terminal programs pick the same color mode on every machine. Remove the
// variables TUIUnsetVars names too, because they override the terminal type.
func TUIEnv() []string {
	return append(DeterministicEnv(), "TERM=xterm-256color", "COLORTERM=truecolor")
}

// TUIUnsetVars returns the names of variables that turn color off or force it
// on regardless of the terminal type.
func TUIUnsetVars() []string {
	return []string{"NO_COLOR", "CLICOLOR", "CLICOLOR_FORCE", "FORCE_COLOR"}
}

// ApplyEnv returns base without the entries named in unset or set by
// overrides, followed by overrides. Entries are KEY=value strings, as from
// os.Environ, and base keeps its order. Names are compared without regard to
// case on Windows, where environment variable names are case-insensitive.
//
// A typical capture command runs with
//
//	cmd.Env = capturecheck.ApplyEnv(os.Environ(), capturecheck.TUIEnv(), capturecheck.TUIUnsetVars()...)
func ApplyEnv(base, overrides []string, unset ...string) []string {
	drop := make(map[string]bool, len(overrides)+len(unset))
	for _, entry := range overrides {
		drop[envName(entry)] = true
	}
	for _, name := range unset {
		drop[normalizeEnvName(name)] = true
	}
	env := make([]string, 0, len(base)+len(overrides))
	for _, entry := range base {
		if !drop[envName(entry)] {
			env = append(env, entry)
		}
	}
	return append(env, overrides...)
}

func envName(entry string) string {
	name, _, _ := strings.Cut(entry, "=")
	return normalizeEnvName(name)
}

func normalizeEnvName(name string) string {
	if runtime.GOOS == "windows" {
		return strings.ToUpper(name)
	}
	return name
}
