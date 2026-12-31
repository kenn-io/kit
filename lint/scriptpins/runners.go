package scriptpins

import (
	"regexp"
	"slices"
	"strings"
)

// RunnerMessage renders the diagnostic for a finding of [ScanRunners].
func (f Finding) RunnerMessage() string {
	return f.Text + ": ad-hoc tool runner; add the tool to a task's `tools` in mise.toml, run `mise lock`, and call `mise run <task>`; for a package in package.json, use a package.json script"
}

const (
	// options skips options, and the values of those that take one, between a
	// program and its subcommand.
	options = `(?:\s+(?:(?:-[CwFE]|--(?:cd|cwd|dir|directory|env|filter|prefix|project|workspace))\s+(?:"[^"]*"|\S+)|-\S+))*`
	// uvOptions does the same between "uv run" and the program it runs.
	uvOptions = `(?:\s+(?:(?:-[pif]|--(?:python|package|extra|group|only-group|no-group|env-file|index|default-index|index-url|extra-index-url|find-links|directory|project|config-file|cache-dir))\s+(?:"[^"]*"|\S+)|-\S+))*?`

	// before is what can come before a program's name, and its directory.
	before = "(?:^|[\\s;&|(\"'`=]|:-)[@+-]*"
	dir    = `(?:[^\s"'=]*/)?`

	// variable sets an environment variable for one command.
	variable = `\w+=(?:"[^"]*"|'[^']*'|[^\s"'])*`
)

var (
	// The first group is the runner. The second is empty when nothing follows
	// it, so that it runs only as the value of a variable.
	runnerForms = []*regexp.Regexp{
		regexp.MustCompile(before + `(` + dir + `(?:(?:npx|pnpx|bunx|uvx)(?:\.(?:cmd|exe|ps1))?` +
			`|mise` + options + `\s+(?:exec|x)` +
			`|npm` + options + `\s+(?:exec|x)` +
			`|(?:pnpm|yarn)` + options + `\s+dlx` +
			`|bun` + options + `\s+x` +
			`|uv` + options + `\s+tool\s+run` +
			`|pipx` + options + `\s+run))` +
			`(?:["']?,?\s+([^\s;&|)<>#])|["'};]|\s*$)`),
		regexp.MustCompile(before + `(` + dir + `uv` + options + `\s+run` + uvOptions + `\s+(?:--with|-w))[\s=]+(\S)`),
	}

	// lead is what can come before a command's first word: the key of a YAML
	// value, a recipe prefix, shell keywords, variables, and wrappers.
	lead = regexp.MustCompile(`^\s*(?:-\s+)?(?:[\w-]+:\s+)?[@+-]*(?:(?:[!{]|if|then|elif|else|while|until|do|time|exec|sudo|env|` + variable + `)\s+)*`)
	// mention starts a command that names programs without running them.
	mention = regexp.MustCompile(`^(?:echo|printf|say|command\s+-[vV]|which|type|hash|where(?:\.exe)?|(?:[ef]?grep|rg|sed|awk|for|case|test|cp|ln|mv|rm|chmod|install)|\[\[?|(?i:get-command|write-\w+|throw))\s`)
	// assigned ends where a value starts, such as NAME := or $name = .
	assigned = regexp.MustCompile(`^\s*(?:(?:export|readonly|local|ARG)\s+)?\$?[\w.-]+(?:\s*[:?+]{0,3}=\s+|\s+[:?+]{0,3}=\s*|[:?+]{0,3}=$)`)
	// wrappers is all that can come before a runner in a value. Other words
	// make the value a sentence.
	wrappers = regexp.MustCompile(`^\s*(?:(?:` + variable + `|\S*retry\S*|env|sudo|exec|time|command|-\S+|[\d.]+\w?|\$[({]\S*[)}])\s+)*(?:\$\{\w+:-)?[@+-]*$`)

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

// runners maps the offset of each ad-hoc runner in command to its text.
func runners(command string, file kind) map[int]string {
	found := map[int]string{}
	for _, form := range runnerForms {
		for _, m := range form.FindAllStringSubmatchIndex(command, -1) {
			at := position(command[:m[2]], file)
			if at.literal {
				continue
			}
			text := at.text
			if value := assigned.FindString(text); value != "" {
				at.value, text = true, text[len(value):]
			}
			if at.value && !wrappers.MatchString(text) || !at.value && (m[4] < 0 || mention.MatchString(text[len(lead.FindString(text)):])) {
				continue
			}
			found[m[2]] = strings.Join(strings.Fields(command[m[2]:m[3]]), " ")
		}
	}
	return found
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
	}
	config := slices.Contains([]kind{packageJSON, hookTOML, hookYAML, miseTOML}, file)
	stack := []frame{{}}
	push := func(f frame) { stack = append(stack, f) }
	for i := 0; i < len(prefix); i++ {
		top, c := &stack[len(stack)-1], prefix[i]
		switch {
		case c == '\\' && file != powershell && top.end != '\'', c == '`' && file == powershell:
			i++
		case c == top.end && len(stack) > 1:
			stack = stack[:len(stack)-1]
		case top.end == '\'' && top.literal:
		case c == '$' && strings.HasPrefix(prefix[i:], "$("):
			i++
			push(frame{start: i + 1, end: ')'})
		case c == '`':
			push(frame{start: i + 1, end: '`'})
		case top.literal:
		case c == '"', c == '\'':
			text := prefix[top.start:i]
			next := frame{start: i + 1, end: c}
			if !commandString.MatchString(text) {
				next.literal = !valueString.MatchString(text)
				next.value = !config
			}
			push(next)
		case c == '(':
			push(frame{start: i + 1, end: ')'})
		case strings.IndexByte(";&|)", c) >= 0:
			top.start = i + 1
			top.value = false
		case c == '#' && (top.end == 0 || top.end == ')') && (i == 0 || strings.IndexByte(" \t", prefix[i-1]) >= 0):
			return place{literal: true}
		}
	}
	last := stack[len(stack)-1]
	last.text = prefix[min(last.start, len(prefix)):]
	return last.place
}
