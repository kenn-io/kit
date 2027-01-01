package scriptpins

import (
	"regexp"
	"strings"
)

// RunnerMessage renders the diagnostic for a finding of [ScanRunners].
func (f Finding) RunnerMessage() string {
	fix := "ad-hoc tool runner; add the tool, with an exact version, to the `tools` of a mise task that calls it by name, run `mise lock`, and use `mise run <task>`; a package.json script can call an installed package by name"
	if withPackage.MatchString(f.Text) {
		fix = "one-off Python package; declare it in the project or in the script's inline metadata, and use plain `uv run`"
	}
	return f.Text + ": " + fix + "; to keep the call, add `# kennlint:ignore tool-runners: <reason>`"
}

const (
	// options skips options, and the values of those that take one, between a
	// program and its subcommand.
	options = `(?:\s+(?:(?:-[CwFE]|--(?:cd|cwd|dir|directory|env|filter|prefix|project|workspace))\s+(?:"[^"]*"|\S+)|-\S+))*`
	// uvOptions does the same between "uv run" and the program it runs.
	uvOptions = `(?:\s+(?:(?:-[pif]|--(?:python|package|extra|group|only-group|no-group|env-file|index|default-index|index-url|extra-index-url|find-links|directory|project|config-file|cache-dir))\s+(?:"[^"]*"|\S+)|-\S+))*?`

	// before is what can come before a program's name, and its directory.
	before = "(?:^|[\\s;&|(\"'`=]|:-)[@+-]*"
	dir    = `(?:[^\s"'=]*[/\\]|[A-Za-z]:\\[^"';&|]*\\)?`
	// windows is the extension of a program on Windows.
	windows = `(?:\.(?:cmd|exe|ps1))?`

	// variable sets an environment variable for one command.
	variable = `\w+=(?:"[^"]*"|'[^']*'|[^\s"'])*`
)

var (
	// The first group is the runner. The second is empty when nothing follows
	// it, so that it runs only as the value of a variable.
	runnerForms = []*regexp.Regexp{
		regexp.MustCompile(before + `(` + dir + `(?:(?:npx|pnpx|bunx|uvx)` + windows +
			`|mise` + windows + options + `\s+(?:exec|x)` +
			`|npm` + windows + options + `\s+(?:exec|x)` +
			`|(?:pnpm|yarn)` + windows + options + `\s+dlx` +
			`|bun` + windows + options + `\s+x` +
			`|uv` + windows + options + `\s+tool\s+run` +
			`|pipx` + windows + options + `\s+run))` +
			`(?:["']?,?\s+([^\s;&|)<>#])|["'};]|\s*$)`),
		regexp.MustCompile(before + `(` + dir + `uv` + windows + options + `\s+run` + uvOptions + `\s+(?:--with|-w))[\s=]+(\S)`),
	}
	withPackage = regexp.MustCompile(`\s(?:--with|-w)$`)

	// lead is what can come before a command's first word: a RUN instruction, a
	// recipe prefix, shell keywords, variables, and wrappers with their options.
	lead = regexp.MustCompile(`^\s*(?:(?i:(?:ONBUILD\s+)?RUN)\s+(?:--\S+\s+)*)?[@+-]*(?:(?:[!{]|if|then|elif|else|while|until|do|(?:time|exec|sudo|env)(?:\s+(?:-[ugC]\s+\S+|-\S+))*|` + variable + `)\s+)*`)
	// mention starts a command that names programs without running them.
	mention = regexp.MustCompile(`^(?:echo|printf|say|command\s+-[vV]|which|type|hash|where(?:\.exe)?|(?:[ef]?grep|rg|sed|awk|for|case|test|cp|ln|mv|rm|chmod|install)|\[\[?|(?i:get-command|write-\w+|throw))\s`)
	// assigned ends where a value starts, such as NAME := or $name = .
	assigned = regexp.MustCompile(`^\s*(?:(?:export|readonly|local|ARG)\s+)?\$?[\w.-]+(?:\s*[:?+]{0,3}=\s+|\s+[:?+]{0,3}=\s*|[:?+]{0,3}=$)`)
	// defaulted starts the default value of a variable.
	defaulted = regexp.MustCompile(`\$\{\w+:[-=]$`)
	// makeMessage prints its text, like echo.
	makeMessage = regexp.MustCompile(`^\$\((?:info|warning|error)\s`)
	// wrappers is all that can come before a runner in a value. Other words
	// make the value a sentence.
	wrappers = regexp.MustCompile(`^\s*(?:(?:` + variable + `|\S*retry\S*|env|sudo|exec|time|command|-\S+|[\d.]+\w?|\$[({]\S*[)}])\s+)*[@+-]*$`)

	// A quoted string holds a command after one of these.
	commandString = regexp.MustCompile(`(?:^|\s)(?:-\w*c|eval)\s+$`)
	valueString   = regexp.MustCompile(`(?:^|[=:\[,])\s*$`)
)

// ScanRunners returns the calls in src that run a tool through an ad-hoc
// runner, such as npx, uvx, or mise exec, in source order. It reads the files
// that Scan reads, and the tasks of mise.toml. The ignore comment is
//
//	# kennlint:ignore tool-runners: <reason>
func ScanRunners(name string, src []byte) ([]Finding, error) {
	return scan(name, src, check{runners, ignoreComment("tool-runners")})
}

// mentions reports a command that names programs without running them.
func mentions(command string) bool {
	return mention.MatchString(command[len(lead.FindString(command)):])
}

// runners maps the offset of each ad-hoc runner in command to its text.
func runners(command string, file kind) map[int]string {
	found := map[int]string{}
	for _, form := range runnerForms {
		// Continue right after each runner, because what follows it can also
		// separate it from the next one.
		for next := 0; ; {
			m := form.FindStringSubmatchIndex(command[next:])
			if m == nil {
				break
			}
			start, end := next+m[2], next+m[3]
			next = end
			if runs(position(command[:start], file), m[4] >= 0) {
				found[start] = strings.Join(strings.Fields(command[start:end]), " ")
			}
		}
	}
	return found
}

// runs reports whether a runner at this place is called, or is a value that a
// command can call later. Without arguments, only a value counts.
func runs(at place, arguments bool) bool {
	if at.literal {
		return false
	}
	text := at.text
	if m := defaulted.FindStringIndex(text); m != nil {
		at.value, text = true, text[:m[0]]
	}
	if value := assigned.FindString(text); value != "" {
		at.value, text = true, text[len(value):]
	}
	if at.value {
		return wrappers.MatchString(text)
	}
	return arguments && !mentions(text)
}

// place describes one position in a command.
type place struct {
	// text is the simple command up to the position.
	text string
	// literal reports a quoted string or a comment, which runs nothing.
	literal bool
	// value reports a quoted string that sets a variable.
	value bool
}

// position describes the end of prefix, following quotes and command
// substitutions.
func position(prefix string, file kind) place {
	type frame struct {
		place
		start int
		end   byte
		// command reports a quoted string that a shell runs.
		command bool
	}
	stack := []frame{{}}
	push := func(f frame) { stack = append(stack, f) }
	for i := 0; i < len(prefix); i++ {
		top, c := &stack[len(stack)-1], prefix[i]
		substitution := strings.HasPrefix(prefix[i:], "$(")
		// Make expands $(...) in single quotes too, and leaves $$(...) to the
		// shell.
		expands := file == makefile && substitution && !strings.HasSuffix(prefix[:i], "$")
		single := top.end == '\'' && !top.command && !expands
		switch {
		case c == '\\' && file != powershell && top.end != '\'', c == '`' && file == powershell:
			i++
		case c == top.end && len(stack) > 1:
			stack = stack[:len(stack)-1]
		case single && (top.literal || substitution || c == '`'):
			// Single quotes keep a substitution as text.
			if substitution {
				i++
			}
		case substitution:
			next := frame{end: ')', literal: expands && makeMessage.MatchString(prefix[i:])}
			if expands && strings.HasPrefix(prefix[i:], "$(shell ") {
				i += len("shell")
			}
			i++
			next.start = i + 1
			push(next)
		case c == '`':
			push(frame{start: i + 1, end: '`'})
		case top.literal:
		case c == '"', c == '\'':
			text := prefix[top.start:i]
			next := frame{start: i + 1, end: c}
			switch {
			case mentions(text):
				next.literal = true
			case commandString.MatchString(text):
				next.command = true
			default:
				next.literal = !valueString.MatchString(text)
				next.value = true
			}
			push(next)
		case c == '(':
			push(frame{start: i + 1, end: ')'})
		case strings.IndexByte(";&|)", c) >= 0:
			top.start = i + 1
			top.value = false
		case c == '#' && (i == top.start || strings.IndexByte(" \t", prefix[i-1]) >= 0):
			switch {
			case top.command:
				top.literal = true
			case top.end == 0, top.end == ')':
				return place{literal: true}
			}
		}
	}
	last := stack[len(stack)-1]
	last.text = prefix[last.start:]
	return last.place
}
