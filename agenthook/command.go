package agenthook

import (
	"cmp"
	"errors"
	"runtime"
	"strings"
)

// Commands contains hook command lines for the current platform, POSIX shells,
// the Win32 argv convention, and PowerShell. Profiles select the command syntax
// their config fields require.
type Commands struct {
	Native     string
	POSIX      string
	Windows    string
	PowerShell string

	// shared is PowerShell with plain words unquoted, for profiles whose only
	// command field also holds the ownership marker.
	shared string
}

// BuildCommand quotes an executable and arguments for agent hook config. It
// returns an error when executable is blank.
func BuildCommand(executable string, arguments ...string) (Commands, error) {
	executable = strings.TrimSpace(executable)
	if executable == "" {
		return Commands{}, errors.New("agent hook executable is required")
	}
	argv := append([]string{executable}, arguments...)
	posix := make([]string, 0, len(argv))
	windows := make([]string, 0, len(argv))
	powerShell := make([]string, 0, len(argv))
	shared := make([]string, 0, len(argv))
	for i, arg := range argv {
		posix = append(posix, quotePOSIXArgument(arg))
		windows = append(windows, quoteWindowsArgument(arg))
		quoted := quotePowerShellArgument(arg)
		powerShell = append(powerShell, quoted)
		plain := arg != "" && strings.IndexFunc(arg, func(r rune) bool { return r != '=' && unsafePOSIXArgumentRune(r) }) == -1
		if i > 0 && plain && (arg[0] != '-' || !strings.ContainsAny(arg, ".:")) {
			quoted = arg // PowerShell splits a bare -name.value or -name:value.
		}
		shared = append(shared, quoted)
	}
	if strings.ContainsAny(executable, "=;,") && !strings.HasPrefix(windows[0], `"`) {
		// cmd.exe ends an unquoted program name at these characters.
		windows[0] = `"` + executable + `"`
	}
	commands := Commands{
		Native:     strings.Join(posix, " "),
		POSIX:      strings.Join(posix, " "),
		Windows:    strings.Join(windows, " "),
		PowerShell: "& " + strings.Join(powerShell, " "),
		shared:     "& " + strings.Join(shared, " "),
	}
	if runtime.GOOS == "windows" {
		commands.Native = commands.Windows
	}
	return commands, nil
}

func resolveCommands(opts InstallOptions) (Commands, error) {
	hasExecutable := strings.TrimSpace(opts.Executable) != ""
	hasOverride := strings.TrimSpace(opts.Command) != "" ||
		strings.TrimSpace(opts.CommandWindows) != "" ||
		strings.TrimSpace(opts.CommandPowerShell) != ""
	if hasExecutable && hasOverride {
		return Commands{}, errors.New("agent hook executable and command override are mutually exclusive")
	}
	if hasExecutable {
		return BuildCommand(opts.Executable, opts.Arguments...)
	}
	if len(opts.Arguments) > 0 {
		return Commands{}, errors.New("agent hook arguments require an executable")
	}
	return Commands{
		Native: opts.Command, POSIX: opts.Command, Windows: opts.CommandWindows,
		PowerShell: opts.CommandPowerShell,
	}, nil
}

func profileCommands(spec profileSpec, commands Commands) (native, windows string) {
	native = commands.Native
	switch spec.windowsCommandStyle {
	case windowsCommandNested:
		// The harness runs commandWindows in PowerShell and command in a POSIX
		// shell on every other platform.
		native = commands.POSIX
		windows = commands.PowerShell
	case windowsCommandPowerShell:
		native = commands.POSIX
		windows = commands.PowerShell
	case windowsCommandNativePowerShell:
		if runtime.GOOS == "windows" {
			native = cmp.Or(commands.shared, commands.PowerShell, commands.Native)
		}
	default:
	}
	return native, windows
}

// formerHandler returns the command fields that earlier kit versions wrote for
// opts, or nil when they are the same or unknown. An unrecorded hook in that form
// is still the application's.
func formerHandler(spec profileSpec, opts InstallOptions) map[string]any {
	commands, err := BuildCommand(opts.Executable, opts.Arguments...)
	if err != nil {
		return nil
	}
	switch spec.windowsCommandStyle {
	case windowsCommandNested:
		return map[string]any{"command": commands.Native, "commandWindows": commands.Windows}
	case windowsCommandNativePowerShell, windowsCommandExec:
		if runtime.GOOS == "windows" {
			return map[string]any{"command": commands.Windows}
		}
	default:
	}
	return nil
}

func quotePOSIXArgument(arg string) string {
	if arg != "" && strings.IndexFunc(arg, unsafePOSIXArgumentRune) == -1 {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", "'\\''") + "'"
}

func unsafePOSIXArgumentRune(r rune) bool {
	return r != '/' && r != '.' && r != '-' && r != '_' && r != '+' && r != ':' &&
		(r < '0' || r > '9') &&
		(r < 'A' || r > 'Z') &&
		(r < 'a' || r > 'z')
}

// quoteWindowsArgument implements the CommandLineToArgvW quoting convention
// and also quotes cmd.exe metacharacters that are literal inside double quotes.
func quoteWindowsArgument(arg string) string {
	if arg != "" && !strings.ContainsAny(arg, " \t\n\v\f\r\"&|<>^()") {
		return arg
	}
	var quoted strings.Builder
	quoted.WriteByte('"')
	backslashes := 0
	for _, r := range arg {
		if r == '\\' {
			backslashes++
			continue
		}
		if r == '"' {
			quoted.WriteString(strings.Repeat("\\", backslashes*2+1))
			quoted.WriteRune(r)
			backslashes = 0
			continue
		}
		quoted.WriteString(strings.Repeat("\\", backslashes))
		backslashes = 0
		quoted.WriteRune(r)
	}
	quoted.WriteString(strings.Repeat("\\", backslashes*2))
	quoted.WriteByte('"')
	return quoted.String()
}

// powerShellSingleQuoteReplacer doubles every character PowerShell recognizes
// as a single-quote string delimiter (ASCII apostrophe plus U+2018..U+201B).
var powerShellSingleQuoteReplacer = strings.NewReplacer(
	"'", "''",
	"\u2018", "\u2018\u2018",
	"\u2019", "\u2019\u2019",
	"\u201a", "\u201a\u201a",
	"\u201b", "\u201b\u201b",
)

func quotePowerShellArgument(arg string) string {
	return "'" + powerShellSingleQuoteReplacer.Replace(arg) + "'"
}
