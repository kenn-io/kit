// Package scriptpins reports tool versions and download checksums written in
// scripts, Makefiles, Dockerfile RUN and ARG instructions, workflow run steps
// and env values, and the commands of package.json and hook configurations.
// Such a pin needs its own update rule, and without one it goes stale
// unnoticed. mise.toml and mise.lock hold both instead.
//
// Parsers for YAML, JSON, and TOML take the commands out of those files. The
// scan for pins then matches text, because one rule set covers all of these
// languages. A line with a verified exception takes a comment with a reason, on
// the same line or alone on the line above:
//
//	# kennlint:ignore script-pins: <reason>
//
// ScanRunners reports ad-hoc tool runners, such as npx, in the same files. It
// parses the commands with a shell parser.
package scriptpins

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/pelletier/go-toml/v2/unstable"
	"gopkg.in/yaml.v3"

	"go.kenn.io/kit/lint/internal/yamlnode"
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
			pinArgument(`[\w.~/-]+@v\d[\w.+-]*`),
		},
		{
			regexp.MustCompile(`\b(?:npx|bunx|bun\s+x|npm\s+(?:exec|x)|(?:pnpm|yarn)\s+dlx|(?:npm|pnpm|bun)\s+(?:install|i|add))\s`),
			pinArgument(`(?:@[\w.-]+/)?[\w.-]+@v?\d[\w.+-]*`),
		},
		{
			regexp.MustCompile(`\b(?:uvx?|pipx?|pip3)\s`),
			pinArgument(`[A-Za-z0-9][\w.-]*(?:\[[\w,.-]+\])?==v?\d[\w.+-]*`),
		},
		{
			regexp.MustCompile(`\b(?:uvx|uv\s+tool\s+(?:run|install))\s`),
			pinArgument(`[A-Za-z0-9][\w.-]*@v?\d[\w.+-]*`),
		},
		{
			regexp.MustCompile(`\bmise\s+(?:install|i|exec|x|use)\s`),
			pinArgument(`(?:\w+:)?[@\w./-]+@v?\d[\w.+-]*`),
		},
	}
	word         = regexp.MustCompile(`[^\s;&|]+`)
	commandBreak = regexp.MustCompile(`[;&|]|\s--(?:\s|$)`)

	// checksum matches 64 hex digits. An image digest has "sha256:" before
	// them; it names a container image, which mise does not install.
	checksum = regexp.MustCompile(`(?:^|\W)(sha256:)?([0-9a-fA-F]{64})\b`)

	// 0.0.0-dev is a placeholder too, but 1.2.3-rc.1 is a release.
	placeholder   = regexp.MustCompile(`(?:^|[^\d.])(?:0\.0\.0(?:[^\d.]|$)|1\.2\.3(?:[^\d.+-]|$))`)
	pseudoVersion = regexp.MustCompile(`\d{14}-[0-9a-f]{12}`)

	comment     = regexp.MustCompile(`^\s*#`)
	instruction = regexp.MustCompile(`(?i)^\s*(?:ONBUILD\s+)?(RUN|ARG|FROM)\s`)
	runFlags    = regexp.MustCompile(`^\s*(?:--\S+\s+)*`)
	execToken   = regexp.MustCompile(`"(?:[^"\\]|\\.)*"|[\[\],]`)
	plainWord   = regexp.MustCompile(`^"[\w./@:=+-]+"$`)
	execEscape  = regexp.MustCompile(`\\.`)
	heredoc     = regexp.MustCompile(`<<-?\s*["']?(\w+)`)
	argName     = regexp.MustCompile(`(?:^|\s)(\w+)=`)
	reference   = regexp.MustCompile(`\$\{?(\w+)`)
	miseConfig  = regexp.MustCompile(`(?:^|/)(?:\.?mise(?:\.[\w-]+)*\.toml|\.?mise/config(?:\.[\w-]+)*\.toml)$`)
	shebang     = regexp.MustCompile(`^#!.*\b(?:ba|da|k|z)?sh\b`)
)

// pinArgument matches a whole command argument, as a flag value or on its own.
// The group is the pin.
func pinArgument(pin string) *regexp.Regexp {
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
	return scan(name, src, check{
		find:   pinned,
		ignore: ignoreComment("script-pins"),
		// mise.toml is where versions belong. Only check that it parses.
		mise: func([]string) bool { return false },
	})
}

// check is one set of rules.
type check struct {
	find   func(source text, file kind) []match
	ignore *regexp.Regexp
	// mise reports the keys of mise.toml whose commands the check reads.
	mise func(key []string) bool
}

// match is a finding at an offset in the file.
type match struct {
	at   int
	text string
}

func ignoreComment(name string) *regexp.Regexp {
	return regexp.MustCompile(`#[ \t]*kennlint:ignore[ \t]+` + name + `[ \t]*:[ \t]*\S`)
}

func scan(name string, src []byte, c check) ([]Finding, error) {
	source := strings.ReplaceAll(strings.TrimPrefix(string(src), "\ufeff"), "\r\n", "\n")
	file := classify(name, src)
	var texts []text
	var err error
	switch file {
	case script, makefile, powershell:
		texts = []text{whole(source)}
	case dockerfile:
		texts = dockerTexts(source)
	case workflow:
		texts, err = yamlTexts(source, "run")
	case hookYAML:
		texts, err = yamlTexts(source, "entry")
	case packageJSON:
		texts, err = scriptTexts(source)
	case hookTOML:
		texts, err = tomlTexts(source, func(key []string) bool { return key[len(key)-1] == "entry" })
	case miseTOML:
		texts, err = tomlTexts(source, c.mise)
	case none:
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	lines := strings.Split(source, "\n")
	starts := lineStarts(source)
	// continues reports whether the command on line n goes on after it. A
	// Dockerfile drops comments between continuation lines.
	continues := func(n int, file kind) bool {
		for n > 0 && comment.MatchString(lines[n]) {
			n--
		}
		return strings.HasSuffix(strings.TrimRight(lines[n], " \t"), continuation(file))
	}
	var findings []Finding
	for _, t := range texts {
		file := cmp.Or(t.file, file)
		for _, m := range c.find(t, file) {
			line, found := slices.BinarySearch(starts, m.at)
			if !found {
				line--
			}
			start, end := line, line
			for start > 0 && continues(start-1, file) {
				start--
			}
			for end+1 < len(lines) && continues(end, file) {
				end++
			}
			if !ignored(c.ignore, lines, start, line, end) {
				findings = append(findings, Finding{Line: line + 1, Column: m.at - starts[line] + 1, Text: m.text})
			}
		}
	}
	slices.SortFunc(findings, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Column, b.Column))
	})
	return findings, nil
}

// text is one or more lines of commands, without the quotes and escapes of the
// file that holds them. at maps the start of each character, and the end, to
// an offset in the file.
type text struct {
	value string
	at    []int
	// name is the length of the NAME= before the value of a variable.
	name int
	// file is set when the text is in another language than the file says.
	file kind
}

func (t text) slice(from, to int) text {
	return text{value: t.value[from:to], at: t.at[from : to+1]}
}

func whole(source string) text {
	at := make([]int, len(source)+1)
	for i := range at {
		at[i] = i
	}
	return text{value: source, at: at}
}

// decoded locates the characters of value, which a parser read from the source
// at pos. It skips what the parser dropped, such as indentation.
func decoded(source string, pos int, value string, escapes bool) text {
	at := make([]int, len(value)+1)
	for i, r := range value {
		size := 1
		for ; pos < len(source); pos++ {
			if escapes && source[pos] == '\\' {
				rest := strings.TrimLeft(source[pos+1:], " \t")
				if strings.HasPrefix(rest, "\n") {
					pos = len(source) - len(rest)
					continue
				}
				// The digits of a longer escape are skipped like indentation.
				size = 2
				break
			}
			if strings.HasPrefix(source[pos:], string(r)) {
				size = len(string(r))
				break
			}
			// A folded line break becomes a space.
			if unicode.IsSpace(r) && unicode.IsSpace(rune(source[pos])) {
				break
			}
		}
		at[i] = pos
		pos = min(pos+size, len(source))
	}
	at[len(value)] = pos
	return text{value: value, at: at}
}

// lineStarts returns the offset of each line.
func lineStarts(source string) []int {
	starts := []int{0}
	for i := range len(source) {
		if source[i] == '\n' {
			starts = append(starts, i+1)
		}
	}
	return starts
}

// yamlTexts returns the values of every key named command, and of every entry
// in an env mapping, which read NAME= value. Action inputs can have any name,
// so it does not read with mappings.
func yamlTexts(source, command string) ([]text, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(source), &doc); err != nil {
		return nil, err
	}
	starts := lineStarts(source)
	scalar := func(node *yaml.Node) text {
		pos := starts[node.Line-1] + node.Column - 1
		switch node.Style &^ yaml.TaggedStyle {
		case yaml.DoubleQuotedStyle:
			pos += strings.IndexByte(source[pos:], '"') + 1
		case yaml.SingleQuotedStyle:
			pos += strings.IndexByte(source[pos:], '\'') + 1
		case yaml.LiteralStyle, yaml.FoldedStyle:
			pos = starts[min(node.Line, len(starts)-1)]
		default: // A plain scalar starts at its first character.
		}
		return decoded(source, pos, node.Value, node.Style&yaml.DoubleQuotedStyle != 0)
	}
	var texts []text
	var walk func(node *yaml.Node, shell string)
	walk = func(node *yaml.Node, shell string) {
		shell = stepShell(node, shell)
		for i, value := range node.Content {
			if node.Kind != yaml.MappingNode {
				walk(value, shell)
				continue
			}
			if i%2 == 0 {
				continue
			}
			switch key := node.Content[i-1]; {
			case key.Value == "with":
			case key.Value == command && value.Kind == yaml.ScalarNode:
				t := scalar(value)
				if isPowerShell(shell, t) {
					t.file = powershell
				}
				texts = append(texts, t)
			case key.Value == "env" && value.Kind == yaml.MappingNode:
				for entry := range slices.Chunk(value.Content, 2) {
					if entry[1].Kind != yaml.ScalarNode {
						continue
					}
					name, t := scalar(entry[0]), scalar(entry[1])
					end := name.at[len(name.value)]
					texts = append(texts, text{
						value: name.value + "= " + t.value,
						at:    slices.Concat(name.at, []int{end}, t.at),
						name:  len(name.value) + 2,
					})
				}
			default:
				walk(value, shell)
			}
		}
	}
	walk(&doc, "")
	return texts, nil
}

// stepShell returns the shell of the steps in a workflow, job, or step, which
// inherits one unless it sets its own. Windows runners use PowerShell.
func stepShell(node *yaml.Node, inherited string) string {
	defaults := yamlnode.MappingValue(yamlnode.MappingValue(node, "defaults"), "run")
	for _, shell := range []*yaml.Node{yamlnode.MappingValue(node, "shell"), yamlnode.MappingValue(defaults, "shell")} {
		if shell != nil && shell.Kind == yaml.ScalarNode {
			return shell.Value
		}
	}
	if runner := yamlnode.MappingValue(node, "runs-on"); inherited == "" && runner != nil && strings.HasPrefix(runner.Value, "windows") {
		return "pwsh"
	}
	return inherited
}

// isPowerShell reports the language of a step. A matrix can choose its shell or
// its runner, so text that is not a shell script also counts as PowerShell.
func isPowerShell(shell string, step text) bool {
	if shell == "" || strings.Contains(shell, "${{") {
		script, _ := parseShell(step)
		return script == nil
	}
	return strings.HasPrefix(shell, "pwsh") || strings.HasPrefix(shell, "powershell")
}

// dockerTexts returns the RUN instructions of a Dockerfile, with their
// here-documents, and the ARG instructions that no FROM uses. FROM sees only
// those before the first one. Renovate reads the others itself.
func dockerTexts(source string) []text {
	lines := strings.Split(source, "\n")
	starts := lineStarts(source)
	file := whole(source)
	images := map[string]bool{}
	stage := false
	var args, texts []text
	for i := 0; i < len(lines); i++ {
		m := instruction.FindStringSubmatchIndex(lines[i])
		if m == nil {
			continue
		}
		name := strings.ToUpper(lines[i][m[2]:m[3]])
		start := i
		for i+1 < len(lines) && (strings.HasSuffix(strings.TrimSpace(lines[i]), `\`) || i > start && comment.MatchString(lines[i])) {
			i++
			if comment.MatchString(lines[i]) {
				// Docker drops the comment and continues the command.
				lines[i] = strings.Repeat(" ", len(lines[i])-1) + `\`
			}
		}
		if end := heredoc.FindStringSubmatch(strings.Join(lines[start:i+1], "\n")); name == "RUN" && end != nil {
			for i+1 < len(lines) && strings.TrimSpace(lines[i]) != end[1] {
				i++
			}
		}
		t := file.slice(starts[start], starts[i]+len(lines[i]))
		t.value = strings.Join(lines[start:i+1], "\n")
		t = t.slice(m[1], len(t.value))
		switch name {
		case "FROM":
			stage = true
			for _, name := range reference.FindAllStringSubmatch(t.value, -1) {
				images[name[1]] = true
			}
		case "ARG":
			if stage {
				texts = append(texts, t)
			} else {
				args = append(args, t)
			}
		case "RUN":
			t = t.slice(len(runFlags.FindString(t.value)), len(t.value))
			t.value = shellForm(t.value)
			texts = append(texts, t)
		}
	}
	args = slices.DeleteFunc(args, func(arg text) bool {
		return slices.ContainsFunc(argName.FindAllStringSubmatch(arg.value, -1), func(name []string) bool { return images[name[1]] })
	})
	return append(args, texts...)
}

// shellForm turns the JSON array of a RUN instruction into a shell command of
// the same length: tool "a b". Other commands are already in that form.
func shellForm(run string) string {
	if json.Unmarshal([]byte(strings.ReplaceAll(run, "\\\n", "")), new([]string)) != nil {
		return run
	}
	return execToken.ReplaceAllStringFunc(run, func(token string) string {
		if len(token) == 1 {
			return " "
		}
		if plainWord.MatchString(token) {
			return " " + token[1:len(token)-1] + " "
		}
		return execEscape.ReplaceAllStringFunc(token, func(escape string) string {
			switch escape {
			case `\n`, `\r`:
				return " \n"
			case `\t`:
				return "  "
			}
			return escape
		})
	})
}

// scriptTexts returns the commands in the scripts object of a package.json
// file.
func scriptTexts(source string) ([]text, error) {
	if strings.TrimSpace(source) == "" {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(source), new(any)); err != nil {
		return nil, fmt.Errorf("invalid JSON: %w", err)
	}
	decoder := json.NewDecoder(strings.NewReader(source))
	// object calls entry at the value of each key.
	object := func(name string, entry func(key json.Token) error) error {
		token, err := decoder.Token()
		if err != nil || token == nil {
			return err
		}
		if token != json.Delim('{') {
			return fmt.Errorf("%s is not a JSON object", name)
		}
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			if err := entry(key); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	}
	var texts []text
	err := object("the file", func(key json.Token) error {
		if key != "scripts" {
			return decoder.Decode(new(json.RawMessage))
		}
		return object("scripts", func(json.Token) error {
			start := int(decoder.InputOffset())
			var value any
			if err := decoder.Decode(&value); err != nil {
				return err
			}
			if command, ok := value.(string); ok {
				start += strings.IndexByte(source[start:], '"') + 1
				texts = append(texts, decoded(source, start, command, true))
			}
			return nil
		})
	})
	return texts, err
}

// tomlTexts returns the strings, also in arrays and inline tables, whose key
// holds commands.
func tomlTexts(source string, command func(key []string) bool) ([]text, error) {
	keys := func(path []string, node *unstable.Node) []string {
		path = slices.Clone(path)
		for it := node.Key(); it.Next(); {
			path = append(path, string(it.Node().Data))
		}
		return path
	}
	var texts []text
	var walk func(path []string, value *unstable.Node)
	walk = func(path []string, value *unstable.Node) {
		switch value.Kind {
		case unstable.String:
			if !command(path) {
				return
			}
			start := int(value.Raw.Offset)
			quote := source[start : start+1]
			start++
			if strings.HasPrefix(source[start:], quote+quote) && value.Raw.Length > 2 {
				start += 2
			}
			texts = append(texts, decoded(source, start, string(value.Data), quote == `"`))
		case unstable.Array:
			for it := value.Children(); it.Next(); {
				walk(path, it.Node())
			}
		case unstable.InlineTable:
			for it := value.Children(); it.Next(); {
				walk(keys(path, it.Node()), it.Node().Value())
			}
		default: // Numbers, booleans, and dates hold no command.
		}
	}
	var parser unstable.Parser
	parser.Reset([]byte(source))
	var table []string
	for parser.NextExpression() {
		if node := parser.Expression(); node.Kind == unstable.KeyValue {
			walk(keys(table, node), node.Value())
		} else {
			table = keys(nil, node)
		}
	}
	err := parser.Error()
	if at, ok := errors.AsType[*unstable.ParserError](err); ok && len(at.Highlight) > 0 {
		start := parser.Shape(parser.Range(at.Highlight)).Start
		err = fmt.Errorf("line %d, column %d: invalid TOML: %w", start.Line, start.Column, err)
	}
	return texts, err
}

func continuation(file kind) string {
	if file == powershell {
		return "`"
	}
	return `\`
}

// segment is where a line of a text starts in a joined command.
type segment struct{ offset, start int }

// pinned returns the pins in each command of source, with its continuation
// lines joined.
func pinned(source text, file kind) []match {
	source = withoutComments(source, file)
	var found []match
	lines := strings.Split(source.value, "\n")
	starts := lineStarts(source.value)
	for next := 0; next < len(lines); {
		var command strings.Builder
		var segments []segment
		for more := true; more && next < len(lines); next++ {
			if comment.MatchString(lines[next]) {
				break
			}
			segments = append(segments, segment{command.Len(), starts[next]})
			var joined string
			joined, more = strings.CutSuffix(strings.TrimRight(lines[next], " \t"), continuation(file))
			command.WriteString(joined + " ")
		}
		if len(segments) == 0 {
			next++
			continue
		}
		for offset, pin := range pins(command.String(), file) {
			at := segments[0]
			for _, s := range segments {
				if s.offset <= offset {
					at = s
				}
			}
			found = append(found, match{source.at[at.start+offset-at.offset], pin})
		}
	}
	return found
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
