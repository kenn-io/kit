package scriptpins

import (
	"regexp"
	"slices"
	"strings"
)

// RunnerMessage renders the diagnostic for a finding of [ScanRunners].
func (f Finding) RunnerMessage() string {
	if strings.HasSuffix(f.Text, " --with") || strings.HasSuffix(f.Text, " -w") {
		return f.Text + ": one-off Python package; declare it in the project or in the script's inline metadata, and use plain `uv run`"
	}
	return f.Text + ": ad-hoc tool runner; add the tool, with an exact version, to the `tools` of a mise task that calls it by name, run `mise lock`, and use `mise run <task>`; a package.json script can call an installed package by name"
}

var (
	// runnerCommands are the subcommands that make a program a runner.
	runnerCommands = map[string][]string{
		"npx": nil, "pnpx": nil, "bunx": nil, "uvx": nil,
		"mise": {"exec", "x"},
		"npm":  {"exec", "x"},
		"pnpm": {"dlx"},
		"yarn": {"dlx"},
		"bun":  {"x"},
		"pipx": {"run"},
	}
	// These options take the next word as their value.
	runnerOptions = regexp.MustCompile(`^(?:-[CwFE]|--(?:cd|cwd|dir|directory|env|filter|prefix|project|workspace))$`)
	uvOptions     = regexp.MustCompile(`^(?:-[pif]|--(?:python|package|extra|group|only-group|no-group|env-file|index|default-index|index-url|extra-index-url|find-links|directory|project|config-file|cache-dir))$`)
	prefixOptions = regexp.MustCompile(`^-[ugC]$`)

	// prefixes run the command that follows them. Make's shell function does
	// too.
	prefixes = []string{"sudo", "env", "exec", "time", "command", "nohup"}
	// mentioning programs take the names of other programs without running
	// them.
	mentioning = regexp.MustCompile(`^(?:echo|printf|say|which|type|hash|where|[ef]?grep|rg|sed|awk|test|\[|cp|ln|mv|rm|chmod|install|get-command|write-\w+|throw)$`)
	// wrapper words can come before a runner in a value. Other words make the
	// value a message.
	wrapper = regexp.MustCompile(`^(?:\S*retry\S*|-\S*|[\d.]+\w?|` + hole + `+)$`)
	setting = regexp.MustCompile(`^[\w.-]+\+?=`)

	shells     = []string{"sh", "bash", "dash", "ash", "ksh", "zsh", "pwsh", "powershell", "cmd", "su", "script", "flock"}
	scriptFlag = regexp.MustCompile(`^(?:-\w*c|/[cC]|-[cC]ommand)$`)
)

// ScanRunners returns the calls in src that run a tool through an ad-hoc
// runner, such as npx, uvx, or mise exec, in source order. It reads the files
// that Scan reads, and the commands of mise.toml. The ignore comment is
//
//	# kennlint:ignore tool-runners: <reason>
func ScanRunners(name string, src []byte) ([]Finding, error) {
	return scan(name, src, check{runners, ignoreComment("tool-runners"), miseCommand})
}

// miseCommand reports whether a key of mise.toml holds commands.
func miseCommand(key []string) bool {
	switch key[0] {
	case "tasks", "hooks":
		if len(key) == 2 {
			return true
		}
	case "task_templates", "watch_files", "deps":
	default:
		return false
	}
	// A deeper key, such as tasks.lint.env.run, is not a command.
	return len(key) <= 3 && slices.Contains([]string{"run", "run_windows", "script", "scripts"}, key[len(key)-1])
}

// runners returns the ad-hoc runners that the commands in source call.
func runners(source text, file kind) []match {
	var found []match
	visitCommands(source, file, func(source text, words []argument, value bool) {
		program := len(words) - len(skipPrefixes(words))
		i := program
		if value {
			for i < len(words) && wrapper.MatchString(words[i].value) {
				i++
			}
		}
		for first := true; i < len(words); first = false {
			length, end := runner(words[i:], i == program)
			// Without arguments, a runner is called later, by a command that
			// uses the value.
			if length == 0 || length == len(words)-i && !value {
				if value && first {
					return
				}
				i++
				continue
			}
			name := strings.NewReplacer("\\\n", " ", "`\n", " ").Replace(source.value[words[i].start:end])
			found = append(found, match{source.at[words[i].start], strings.Join(strings.Fields(name), " ")})
			i += length
		}
	})
	return found
}

// runner returns the number of words at the start of words that name an ad-hoc
// runner, and where they end.
func runner(words []argument, program bool) (length, end int) {
	// A later word with a space is text, such as "see docs/npx".
	if !program && strings.ContainsAny(words[0].value, " \t\n") {
		return 0, 0
	}
	name := programName(words[0])
	if name == "uv" {
		return uvRunner(words)
	}
	subcommands, ok := runnerCommands[name]
	if !ok {
		return 0, 0
	}
	if subcommands == nil {
		return 1, words[0].end
	}
	if i := skipOptions(words, 1, runnerOptions); i < len(words) && slices.Contains(subcommands, words[i].value) {
		return i + 1, words[i].end
	}
	return 0, 0
}

// uvRunner matches uv tool run, and uv run with an extra package.
func uvRunner(words []argument) (length, end int) {
	i := skipOptions(words, 1, uvOptions)
	if i == len(words) {
		return 0, 0
	}
	if words[i].value == "tool" {
		if i = skipOptions(words, i+1, uvOptions); i < len(words) && words[i].value == "run" {
			return i + 1, words[i].end
		}
		return 0, 0
	}
	if words[i].value != "run" {
		return 0, 0
	}
	stop := skipOptions(words, i+1, uvOptions)
	for i++; i < stop; i++ {
		switch option, _, _ := strings.Cut(words[i].value, "="); option {
		case "--with", "-w":
			return i + 1, words[i].start + len(option)
		}
	}
	return 0, 0
}

// skipOptions returns the index of the first word from i that is not an option
// or its value.
func skipOptions(words []argument, i int, withValue *regexp.Regexp) int {
	for i < len(words) && strings.HasPrefix(words[i].value, "-") {
		if withValue.MatchString(words[i].value) {
			i++
		}
		i++
	}
	return min(i, len(words))
}

// programName returns the name of a program without its directory and its
// extension on Windows.
func programName(w argument) string {
	name := strings.ToLower(w.value[strings.LastIndexAny(w.value, `/\`)+1:])
	for _, extension := range []string{".exe", ".cmd", ".ps1"} {
		name = strings.TrimSuffix(name, extension)
	}
	return name
}

// skipPrefixes returns the command that prefixes such as sudo and NAME=value
// run.
func skipPrefixes(words []argument) []argument {
	for len(words) > 0 {
		switch name := programName(words[0]); {
		case name == "command" && len(words) > 1 && strings.EqualFold(words[1].value, "-v"):
			return words
		case slices.Contains(prefixes, name):
			words = words[skipOptions(words, 1, prefixOptions):]
		case setting.MatchString(words[0].value):
			words = words[1:]
		default:
			return words
		}
	}
	return nil
}

// mentions reports a command that names programs without running them.
func mentions(program []argument) bool {
	name := programName(program[0])
	return name == "command" || mentioning.MatchString(name)
}

func hasShell(words []argument) bool {
	return slices.ContainsFunc(words, func(w argument) bool { return slices.Contains(shells, programName(w)) })
}

// runsScript reports whether the word after these is a script, as in
// bash -c "..." and eval "...".
func runsScript(before []argument) bool {
	if len(before) == 0 {
		return false
	}
	return before[0].value == "eval" || scriptFlag.MatchString(before[len(before)-1].value) && hasShell(before)
}
