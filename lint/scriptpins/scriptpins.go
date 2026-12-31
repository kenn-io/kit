// Package scriptpins reports tool versions and download checksums written in
// shell and PowerShell scripts, Makefiles, workflow run steps, and Dockerfile
// RUN instructions. Such a pin needs its own update rule, and without one it
// goes stale unnoticed. mise.toml and mise.lock hold both instead.
//
// The scan matches text, because one rule set covers four languages. A line
// with a verified exception takes a comment with a reason, on the same line or
// alone on the line above:
//
//	# kennlint:ignore script-pins: <reason>
package scriptpins

import (
	"bytes"
	"cmp"
	"path"
	"regexp"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Finding is one pin. Line and Column are 1-based.
type Finding struct {
	Line, Column int
	// Text is the pin as written.
	Text string
}

// Message renders the diagnostic for a finding.
func (f Finding) Message() string {
	return f.Text + `: tool version or checksum written in a script; add the tool to mise.toml as "latest", run ` + "`mise lock`, and use `mise run`"
}

const (
	version = `v?\d+(?:\.\d+)+[\w.+-]*`
	// args skips arguments up to the pinned one, within one command and
	// before a bare "--".
	args = `(?:\s+(?:[^\s;&|-][^\s;&|]*|-[^\s;&|-][^\s;&|]*|--[^\s;&|]+|-))*?\s+`
	flag = `["']?(?:-[\w-]+=)?["']?`
)

// Each rule's first group starts the pin. A second group is the version of the
// variable in the first.
var rules = []*regexp.Regexp{
	// NAME_VERSION=1.2.3, ${NAME_VERSION:-1.2.3}, and $NameVersion = '1.2.3'.
	regexp.MustCompile(`(?i)\b([a-z]\w*version)\}?(?::?[-=]|\s*[:?+]{0,3}=\s*["']?(?:\$\{\w+:?[-=])?["']?)(` + version + `)`),
	// go run example.com/cmd@v1.2.3.
	regexp.MustCompile(`\bgo\s+(?:run|install)\b` + args + `["']?([\w.~/-]+@v\d[\w.+-]*)`),
	// npx pkg@1.2.3 and its equivalents.
	regexp.MustCompile(`\b(?:npx|bunx|bun\s+x|npm\s+(?:exec|x)|(?:pnpm|yarn)\s+dlx)\b` + args + flag + `((?:@[\w.-]+/)?[\w.-]+@v?\d[\w.+-]*)`),
	regexp.MustCompile(`\b(?:npm|pnpm|bun)\s+(?:install|i|add)\b` + args + flag + `((?:@[\w.-]+/)?[\w.-]+@v?\d[\w.+-]*)`),
	// uvx pkg==1.2.3 and its equivalents.
	regexp.MustCompile(`\b(?:uvx?|pipx?|pip3)\b` + args + flag + `([A-Za-z0-9][\w.-]*(?:\[[\w,.-]+\])?==v?\d[\w.+-]*)`),
	regexp.MustCompile(`\b(?:uvx|uv\s+tool\s+(?:run|install))\b` + args + flag + `([A-Za-z0-9][\w.-]*@v?\d[\w.+-]*)`),
	// mise exec tool@1.2.3.
	regexp.MustCompile(`\bmise\s+(?:install|i|exec|x|use)\b` + args + `["']?((?:\w+:)?[@\w./-]+@v?\d[\w.+-]*)`),
	// A release download URL that contains a version.
	regexp.MustCompile(`(https?://[^\s"'/]+/[^\s"']*/releases/download/[^\s"'/]*\d\.\d[^\s"']*)`),
	regexp.MustCompile(`(https?://[^\s"'/]+/[^\s"']*\d\.\d[^\s"']*\.(?:tar\.\w+|tgz|zip|deb|rpm|pkg|dmg|msi|exe|AppImage)\b)`),
}

var (
	// checksum matches 64 hex digits; the group is what comes before them.
	checksum    = regexp.MustCompile(`(?:^|[^\w])([0-9a-fA-F]{64})\b`)
	placeholder = regexp.MustCompile(`(?:^|\D)0\.0\.0(?:\D|$)`)
	ignore      = regexp.MustCompile(`#[ \t]*kennlint:ignore[ \t]+script-pins[ \t]*:[ \t]*\S`)
	comment     = regexp.MustCompile(`^\s*#`)
	run         = regexp.MustCompile(`(?i)^\s*(?:ONBUILD\s+)?RUN\s`)
	heredoc     = regexp.MustCompile(`<<-?\s*["']?(\w+)`)
	shebang     = regexp.MustCompile(`^#!.*\b(?:ba|da|k|z)?sh\b`)
)

type kind int

const (
	none kind = iota
	script
	powershell
	workflow
	dockerfile
)

func classify(name string, src []byte) kind {
	name = strings.ToLower(name)
	base := path.Base(name)
	switch ext := path.Ext(base); {
	case slices.Contains([]string{".sh", ".bash", ".zsh", ".mk"}, ext), base == "makefile", base == "gnumakefile":
		return script
	case ext == ".ps1", ext == ".psm1":
		return powershell
	case ext == ".yml" || ext == ".yaml":
		if slices.Contains(strings.Split(path.Dir(name), "/"), ".github") || strings.HasPrefix(base, "action.") {
			return workflow
		}
	case base == "containerfile", base == "dockerfile", ext == ".dockerfile", strings.HasPrefix(base, "dockerfile."):
		return dockerfile
	case ext == "" && shebang.Match(src):
		return script
	}
	return none
}

// Scan returns the pins in src, in source order. The slash-separated name
// decides how to read it; files that hold no scripts return no findings.
func Scan(name string, src []byte) ([]Finding, error) {
	lines := strings.Split(strings.ReplaceAll(string(src), "\r\n", "\n"), "\n")
	continuation := `\`
	switch classify(name, src) {
	case script:
	case powershell:
		continuation = "`"
	case workflow:
		keep, err := runSteps(src, lines)
		if err != nil {
			return nil, err
		}
		blankExcept(lines, keep)
	case dockerfile:
		blankExcept(lines, runInstructions(lines))
	default:
		return nil, nil
	}
	return scanLines(lines, continuation), nil
}

func blankExcept(lines []string, keep []bool) {
	for i := range lines {
		if !keep[i] && !comment.MatchString(lines[i]) {
			lines[i] = ""
		}
	}
}

// runSteps marks the lines of every run value. YAML indents them deeper than
// the run key, in each scalar style. Folded lines gain a continuation.
func runSteps(src []byte, lines []string) ([]bool, error) {
	var doc yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(src)).Decode(&doc); err != nil && len(bytes.TrimSpace(src)) > 0 {
		return nil, err
	}
	keep := make([]bool, len(lines))
	var walk func(*yaml.Node)
	walk = func(node *yaml.Node) {
		for i, child := range node.Content {
			if node.Kind == yaml.MappingNode && i%2 == 0 && child.Value == "run" && node.Content[i+1].Kind == yaml.ScalarNode {
				keep[child.Line-1] = true
				for n := child.Line; n < len(lines); n++ {
					text := strings.TrimLeft(lines[n], " ")
					if text != "" && len(lines[n])-len(text) < child.Column {
						break
					}
					keep[n] = true
					if n > child.Line && node.Content[i+1].Style == yaml.FoldedStyle {
						lines[n-1] += ` \` // YAML folds these lines into one command
					}
				}
			}
			walk(child)
		}
	}
	walk(&doc)
	return keep, nil
}

// runInstructions marks the lines of RUN instructions, with their
// continuations and here-documents.
func runInstructions(lines []string) []bool {
	keep := make([]bool, len(lines))
	for i := 0; i < len(lines); i++ {
		if !run.MatchString(lines[i]) {
			continue
		}
		start := i
		for i+1 < len(lines) && (strings.HasSuffix(strings.TrimSpace(lines[i]), `\`) || i > start && comment.MatchString(lines[i])) {
			i++
		}
		if m := heredoc.FindStringSubmatch(strings.Join(lines[start:i+1], "\n")); m != nil {
			for i+1 < len(lines) && strings.TrimSpace(lines[i]) != m[1] {
				i++
			}
		}
		for n := start; n <= i; n++ {
			keep[n] = true
		}
	}
	return keep
}

// segment is where a line of the source starts in a joined command.
type segment struct{ offset, line int }

// scanLines applies the rules to each command, with its continuation lines
// joined.
func scanLines(lines []string, continuation string) []Finding {
	var findings []Finding
	for start := 0; start < len(lines); {
		var command strings.Builder
		var segments []segment
		end := start
		for more := true; more && end < len(lines); end++ {
			if comment.MatchString(lines[end]) {
				// A Dockerfile drops comments between continuation lines.
				more = end > start
				continue
			}
			segments = append(segments, segment{command.Len(), end})
			var text string
			text, more = strings.CutSuffix(strings.TrimRight(lines[end], " \t"), continuation)
			command.WriteString(text + " ")
		}
		for offset, text := range pins(command.String()) {
			var at segment
			for _, s := range segments {
				if s.offset <= offset {
					at = s
				}
			}
			if !ignored(lines, start, at.line, end-1) {
				findings = append(findings, Finding{Line: at.line + 1, Column: offset - at.offset + 1, Text: text})
			}
		}
		start = end
	}
	slices.SortFunc(findings, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Column, b.Column))
	})
	return findings
}

// pins maps the offset of each pin in command to its text.
func pins(command string) map[int]string {
	found := map[int]string{}
	for _, rule := range rules {
		for _, m := range rule.FindAllStringSubmatchIndex(command, -1) {
			text := command[m[2]:m[3]]
			if len(m) > 4 {
				text += "=" + command[m[4]:m[5]]
			}
			if !placeholder.MatchString(text) {
				found[m[2]] = text
			}
		}
	}
	for _, m := range checksum.FindAllStringSubmatchIndex(command, -1) {
		text := command[m[2]:m[3]]
		// An image digest names a container image, which mise does not install.
		// One digit repeated is a placeholder.
		if !strings.HasSuffix(command[:m[2]], "sha256:") && strings.Trim(text, text[:1]) != "" {
			found[m[2]] = text
		}
	}
	return found
}

// ignored reports a reasoned ignore comment on the pin's line, at the end of
// its command, or alone on the line above either.
func ignored(lines []string, start, line, end int) bool {
	above := func(n int) bool {
		return n > 0 && comment.MatchString(lines[n-1]) && ignore.MatchString(lines[n-1])
	}
	return ignore.MatchString(lines[line]) || ignore.MatchString(lines[end]) || above(line) || above(start)
}
