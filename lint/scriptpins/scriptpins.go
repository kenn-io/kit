// Package scriptpins reports tool versions and download checksums written in
// scripts, Makefiles, Dockerfile RUN and ARG instructions, workflow run steps
// and env values, and the commands of package.json and hook configurations.
// Such a pin needs its own update rule, and without one it goes stale
// unnoticed. mise.toml and mise.lock hold both instead.
//
// The scan matches text, because one rule set covers all of these languages. A
// line with a verified exception takes a comment with a reason, on the same
// line or alone on the line above:
//
//	# kennlint:ignore script-pins: <reason>
//
// ScanRunners reports ad-hoc tool runners, such as npx, in the same files.
package scriptpins

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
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
	return f.Text + `: tool version or checksum written in a script; add the tool to mise.toml with an exact version, run ` + "`mise lock`, and use `mise run`"
}

var (
	// NAME_VERSION=1.4.0, ${NAME_VERSION:-1.4.0}, and $NameVersion = '1.4.0'.
	assignment = regexp.MustCompile(`(?i)(?:^|[^\w.-])(\w*version)\}?(?::?[-=]|\s*[:?+]{0,3}=\s*["']?(?:\$\{\w+:?[-=])?["']?)(v?\d+(?:\.\d+)+[\w.+-]*)`)

	// markup ends inside a tag, such as <?xml version="1.0".
	markup = regexp.MustCompile(`<\??\w[^<>]*$`)

	// Download URLs that contain a version.
	urls = []*regexp.Regexp{
		regexp.MustCompile(`https?://[^\s"'/]+/[^\s"']*/releases/download/[^\s"'/]*\d\.\d[^\s"']*`),
		regexp.MustCompile(`https?://[^\s"'/]+/[^\s"']*\d\.\d[^\s"']*\.(?:tar\.\w+|tgz|zip|deb|rpm|pkg|dmg|msi|exe|AppImage)\b`),
	}

	// commands pairs a package command with the form of a pinned package among
	// its arguments.
	commands = []struct{ name, pin *regexp.Regexp }{
		{
			regexp.MustCompile(`\bgo\s+(?:run|install)\s`),
			argument(`[\w.~/-]+@v\d[\w.+-]*`),
		},
		{
			regexp.MustCompile(`\b(?:npx|bunx|bun\s+x|npm\s+(?:exec|x)|(?:pnpm|yarn)\s+dlx|(?:npm|pnpm|bun)\s+(?:install|i|add))\s`),
			argument(`(?:@[\w.-]+/)?[\w.-]+@v?\d[\w.+-]*`),
		},
		{
			regexp.MustCompile(`\b(?:uvx?|pipx?|pip3)\s`),
			argument(`[A-Za-z0-9][\w.-]*(?:\[[\w,.-]+\])?==v?\d[\w.+-]*`),
		},
		{
			regexp.MustCompile(`\b(?:uvx|uv\s+tool\s+(?:run|install))\s`),
			argument(`[A-Za-z0-9][\w.-]*@v?\d[\w.+-]*`),
		},
		{
			regexp.MustCompile(`\bmise\s+(?:install|i|exec|x|use)\s`),
			argument(`(?:\w+:)?[@\w./-]+@v?\d[\w.+-]*`),
		},
	}
	word         = regexp.MustCompile(`[^\s;&|]+`)
	commandBreak = regexp.MustCompile(`[;&|]|\s--(?:\s|$)`)

	// checksum matches 64 hex digits. An image digest has "sha256:" before
	// them; it names a container image, which mise does not install.
	checksum = regexp.MustCompile(`(?:^|\W)(sha256:)?([0-9a-fA-F]{64})\b`)

	placeholder   = regexp.MustCompile(`(?:^|[^\d.])(?:0\.0\.0|1\.2\.3)(?:[^\d.]|$)`)
	pseudoVersion = regexp.MustCompile(`\d{14}-[0-9a-f]{12}`)

	comment     = regexp.MustCompile(`^\s*#`)
	instruction = regexp.MustCompile(`(?i)^\s*(?:ONBUILD\s+)?(RUN|ARG|FROM)\s`)
	heredoc     = regexp.MustCompile(`<<-?\s*["']?(\w+)`)
	argName     = regexp.MustCompile(`\s(\w+)=`)
	reference   = regexp.MustCompile(`\$\{?(\w+)`)
	hookEntry   = regexp.MustCompile(`\bentry\s*=\s*("""|''')?`)
	taskRun     = regexp.MustCompile(`\brun(?:_windows)?\s*=\s*("""|''')?`)
	taskString  = regexp.MustCompile(`^\s*[\w.:"-]+\s*=\s*("""|'''|["'\[])`)
	miseConfig  = regexp.MustCompile(`(?:^|/)(?:\.?mise(?:\.[\w-]+)*\.toml|\.?mise/config(?:\.[\w-]+)*\.toml)$`)
	tomlTable   = regexp.MustCompile(`^\s*\[+\s*([^\]]*?)\s*\]`)
	shebang     = regexp.MustCompile(`^#!.*\b(?:ba|da|k|z)?sh\b`)
)

// argument matches a whole command argument, as a flag value or on its own.
// The group is the pin.
func argument(pin string) *regexp.Regexp {
	return regexp.MustCompile(`^\\?["']?(?:-[\w-]+=)?\\?["']?(` + pin + `)`)
}

type kind int

const (
	none kind = iota
	script
	makefile
	powershell
	workflow
	dockerfile
	packageJSON
	hookTOML
	hookYAML
	miseTOML
)

func classify(name string, src []byte) kind {
	name = strings.ToLower(name)
	base := path.Base(name)
	switch ext := path.Ext(base); {
	case base == "package.json":
		return packageJSON
	case base == "prek.toml":
		return hookTOML
	case miseConfig.MatchString(name):
		return miseTOML
	case base == ".pre-commit-config.yaml", base == ".pre-commit-config.yml":
		return hookYAML
	case base == "makefile", base == "gnumakefile", ext == ".mk":
		return makefile
	case ext == ".sh", ext == ".bash", ext == ".zsh":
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
// decides how to read it; other files return no findings.
func Scan(name string, src []byte) ([]Finding, error) {
	if classify(name, src) == miseTOML {
		return nil, nil
	}
	return scan(name, src, check{pins, ignoreComment("script-pins")})
}

// check is one set of rules.
type check struct {
	// find maps the offset of each finding in a command to its text.
	find   func(command string, file kind) map[int]string
	ignore *regexp.Regexp
}

func ignoreComment(name string) *regexp.Regexp {
	return regexp.MustCompile(`#[ \t]*kennlint:ignore[ \t]+` + name + `[ \t]*:[ \t]*\S`)
}

func scan(name string, src []byte, c check) ([]Finding, error) {
	src = bytes.ReplaceAll(src, []byte("\r\n"), []byte("\n"))
	lines := strings.Split(string(src), "\n")
	keep := make([]bool, len(lines))
	var err error
	file := classify(name, src)
	switch file {
	case script, makefile, powershell:
		return scanLines(lines, file, c), nil
	case workflow:
		err = keepYAML(src, lines, keep, "run")
	case hookYAML:
		err = keepYAML(src, lines, keep, "entry")
	case dockerfile:
		keepInstructions(lines, keep)
	case packageJSON:
		err = keepScripts(src, keep)
	case hookTOML:
		keepStrings(lines, keep, func(string) *regexp.Regexp { return hookEntry })
	case miseTOML:
		keepStrings(lines, keep, func(table string) *regexp.Regexp {
			if table == "tasks" || table == "hooks" {
				return taskString
			}
			return taskRun
		})
	default:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	for i := range lines {
		if !keep[i] && !comment.MatchString(lines[i]) {
			lines[i] = ""
		}
	}
	return scanLines(lines, file, c), nil
}

// keepYAML marks the values of every key named command, and of every entry in
// an env mapping. YAML indents a value deeper than its key, in each scalar
// style. Folded lines gain a continuation, and env entries an equals sign.
func keepYAML(src []byte, lines []string, keep []bool, command string) error {
	var doc yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(src)).Decode(&doc); err != nil && len(bytes.TrimSpace(src)) > 0 {
		return err
	}
	mark := func(key, value *yaml.Node) {
		if value.Kind != yaml.ScalarNode {
			return
		}
		keep[key.Line-1] = true
		for n := key.Line; n < len(lines); n++ {
			text := strings.TrimLeft(lines[n], " ")
			if text != "" && len(lines[n])-len(text) < key.Column {
				break
			}
			keep[n] = true
			if n > key.Line && value.Style == yaml.FoldedStyle {
				lines[n-1] += ` \`
			}
		}
	}
	var walk func(*yaml.Node)
	walk = func(node *yaml.Node) {
		for i, value := range node.Content {
			walk(value)
			if node.Kind != yaml.MappingNode || i%2 == 0 {
				continue
			}
			switch key := node.Content[i-1]; {
			case key.Value == command:
				mark(key, value)
			case key.Value == "env" && value.Kind == yaml.MappingNode:
				for j := 0; j+1 < len(value.Content); j += 2 {
					name := value.Content[j]
					mark(name, value.Content[j+1])
					line := lines[name.Line-1]
					if start := name.Column - 1; start <= len(line) {
						lines[name.Line-1] = line[:start] + strings.Replace(line[start:], ":", "=", 1)
					}
				}
			}
		}
	}
	walk(&doc)
	return nil
}

// keepInstructions marks RUN instructions, with their continuations and
// here-documents, and ARG instructions that no FROM uses. Renovate reads the
// others itself.
func keepInstructions(lines []string, keep []bool) {
	images := map[string]bool{}
	type span struct{ start, end int }
	var args []span
	for i := 0; i < len(lines); i++ {
		m := instruction.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		start := i
		for i+1 < len(lines) && (strings.HasSuffix(strings.TrimSpace(lines[i]), `\`) || i > start && comment.MatchString(lines[i])) {
			i++
		}
		text := strings.Join(lines[start:i+1], "\n")
		switch strings.ToUpper(m[1]) {
		case "FROM":
			for _, name := range reference.FindAllStringSubmatch(text, -1) {
				images[name[1]] = true
			}
		case "ARG":
			args = append(args, span{start, i + 1})
		case "RUN":
			if end := heredoc.FindStringSubmatch(text); end != nil {
				for i+1 < len(lines) && strings.TrimSpace(lines[i]) != end[1] {
					i++
				}
			}
			for n := start; n <= i; n++ {
				keep[n] = true
			}
		}
	}
	for _, arg := range args {
		names := argName.FindAllStringSubmatch(strings.Join(lines[arg.start:arg.end], "\n"), -1)
		if slices.ContainsFunc(names, func(name []string) bool { return images[name[1]] }) {
			continue
		}
		for n := arg.start; n < arg.end; n++ {
			keep[n] = true
		}
	}
}

// keepScripts marks the lines of the scripts object in a package.json file.
func keepScripts(src []byte, keep []bool) error {
	decoder := json.NewDecoder(bytes.NewReader(src))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return cmp.Or(err, errors.New("not a JSON object"))
	}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return err
		}
		start := decoder.InputOffset()
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		if key == "scripts" {
			first := bytes.Count(src[:start], []byte("\n"))
			last := first + bytes.Count(src[start:decoder.InputOffset()], []byte("\n"))
			for n := first; n <= last; n++ {
				keep[n] = true
			}
		}
	}
	return nil
}

// keepStrings marks the TOML values that the key pattern of their table
// matches, in every string style and in arrays. The group is what opens the
// value.
func keepStrings(lines []string, keep []bool, key func(table string) *regexp.Regexp) {
	table := ""
	for i := 0; i < len(lines); i++ {
		if m := tomlTable.FindStringSubmatch(lines[i]); m != nil {
			table = m[1]
			continue
		}
		m := key(table).FindStringSubmatchIndex(lines[i])
		if m == nil {
			continue
		}
		keep[i] = true
		value := lines[i][m[1]:]
		if m[2] >= 0 {
			value = lines[i][m[2]:]
		}
		var last func(string) bool
		switch {
		case strings.HasPrefix(value, `"""`), strings.HasPrefix(value, "'''"):
			if strings.Contains(value[3:], value[:3]) {
				continue
			}
			last = func(line string) bool { return strings.Contains(line, value[:3]) }
		case strings.HasPrefix(value, "[") && !strings.Contains(value, "]"):
			last = func(line string) bool {
				line = strings.TrimSpace(line)
				return strings.HasPrefix(line, "]") || strings.HasSuffix(line, "]")
			}
		default:
			continue
		}
		for i+1 < len(lines) {
			i++
			keep[i] = true
			if last(lines[i]) {
				break
			}
		}
	}
}

// segment is where a line of the source starts in a joined command.
type segment struct{ offset, line int }

// scanLines applies the rules to each command, with its continuation lines
// joined.
func scanLines(lines []string, file kind, c check) []Finding {
	continuation := `\`
	if file == powershell {
		continuation = "`"
	}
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
		for offset, text := range c.find(command.String(), file) {
			var at segment
			for _, s := range segments {
				if s.offset <= offset {
					at = s
				}
			}
			if !ignored(c.ignore, lines, start, at.line, end-1) {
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
func pins(command string, file kind) map[int]string {
	found := map[int]string{}
	add := func(offset int, text string) {
		if !placeholder.MatchString(text) || pseudoVersion.MatchString(text) {
			found[offset] = text
		}
	}
	for _, m := range assignment.FindAllStringSubmatchIndex(command, -1) {
		name := command[m[2]:m[3]]
		// A Makefile's own VERSION is the version it builds.
		if strings.EqualFold(name, "version") && (file == makefile || markup.MatchString(command[:m[2]])) {
			continue
		}
		add(m[2], name+"="+command[m[4]:m[5]])
	}
	for _, url := range urls {
		for _, m := range url.FindAllStringIndex(command, -1) {
			add(m[0], command[m[0]:m[1]])
		}
	}
	for _, c := range commands {
		for _, m := range c.name.FindAllStringIndex(command, -1) {
			// Start at the space, so that a bare "--" right after it counts.
			start := m[1] - 1
			arguments := command[start:]
			if stop := commandBreak.FindStringIndex(arguments); stop != nil {
				arguments = arguments[:stop[0]]
			}
			for _, w := range word.FindAllStringIndex(arguments, -1) {
				if pin := c.pin.FindStringSubmatchIndex(arguments[w[0]:w[1]]); pin != nil {
					add(start+w[0]+pin[2], arguments[w[0]+pin[2]:w[0]+pin[3]])
				}
			}
		}
	}
	for _, m := range checksum.FindAllStringSubmatchIndex(command, -1) {
		text := command[m[4]:m[5]]
		// A repeated pattern such as 0123456789abcdef is a test value.
		if m[2] < 0 && strings.Repeat(text[:16], 4) != text {
			found[m[4]] = text
		}
	}
	return found
}

// ignored reports a reasoned ignore comment on the pin's line, at the end of
// its command, or alone on the line above either.
func ignored(ignore *regexp.Regexp, lines []string, start, line, end int) bool {
	above := func(n int) bool {
		return n > 0 && comment.MatchString(lines[n-1]) && ignore.MatchString(lines[n-1])
	}
	return ignore.MatchString(lines[line]) || ignore.MatchString(lines[end]) || above(line) || above(start)
}
