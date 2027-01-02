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
	assignment = regexp.MustCompile(`(?i)(?:\$\{(\w*version):?-["']?|(?:^|[^\w.-])(\w*version)\}?\s*[:?+]{0,3}=\s*["']?(?:\$\{\w+:?[-=])?["']?)(v?\d+(?:\.\d+)+[\w.+-]*)`)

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
	// An ignore comment in quotes is text.
	comments := []byte(source)
	for _, t := range texts {
		if t.name == 0 {
			for _, m := range c.ignore.FindAllStringIndex(withoutComments(t, cmp.Or(t.file, file)).value, -1) {
				comments[t.at[m[0]]] = ' '
			}
		}
	}
	commentLines := strings.Split(string(comments), "\n")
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
			// package.json has no comments, so a match there is other text.
			if file == packageJSON || !ignored(c.ignore, commentLines, start, line, end) {
				findings = append(findings, Finding{Line: line + 1, Column: m.at - starts[line] + 1, Text: m.text})
			}
		}
	}
	slices.SortFunc(findings, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Column, b.Column))
	})
	return slices.Compact(findings), nil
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
	// words are the arguments of a command that no shell splits.
	words []span
}

// span is a part of a text.
type span struct{ start, end int }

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
	// A job can have any name, such as env.
	var walk func(node *yaml.Node, shell string, jobs bool)
	walk = func(node *yaml.Node, shell string, jobs bool) {
		shell = stepShell(node, shell)
		for i, value := range node.Content {
			if node.Kind != yaml.MappingNode {
				walk(value, shell, false)
				continue
			}
			if i%2 == 0 {
				continue
			}
			switch key := node.Content[i-1]; {
			case jobs:
				walk(value, shell, false)
			case key.Value == "with":
			case key.Value == command && value.Kind == yaml.ScalarNode:
				t := scalar(value)
				for _, t.file = range languages(shell, t) {
					texts = append(texts, t)
				}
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
				walk(value, shell, key.Value == "jobs")
			}
		}
	}
	walk(&doc, "", false)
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
	runner := yamlnode.MappingValue(node, "runs-on")
	switch {
	case inherited != "" || runner == nil:
		return inherited
	case strings.Contains(runner.Value, expression):
		return expression
	case isWindows(runner):
		return "pwsh"
	}
	return inherited
}

// isWindows reports whether a label of a runner names Windows.
func isWindows(runner *yaml.Node) bool {
	switch {
	case runner == nil:
		return false
	case runner.Kind == yaml.MappingNode:
		return isWindows(yamlnode.MappingValue(runner, "labels"))
	}
	return strings.HasPrefix(strings.ToLower(runner.Value), "windows") || slices.ContainsFunc(runner.Content, isWindows)
}

// expression starts a value that GitHub computes, such as ${{ matrix.os }}.
const expression = "${{"

// languages returns the languages to read a step in. An expression for its
// shell or its runner can select either.
func languages(shell string, step text) []kind {
	switch {
	case strings.Contains(shell, expression):
		return []kind{script, powershell}
	case strings.HasPrefix(shell, "pwsh"), strings.HasPrefix(shell, "powershell"):
		return []kind{powershell}
	case shell == "":
		if parsed, _ := parseShell(step); parsed == nil {
			return []kind{powershell}
		}
	}
	return []kind{script}
}

// dockerTexts returns the RUN instructions of a Dockerfile, with their
// here-documents, and the ARG values that no FROM uses. FROM sees only those
// before the first one. Renovate reads the others itself.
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
		instruction := func() text {
			t := file.slice(starts[start], starts[i]+len(lines[i]))
			t.value = strings.Join(lines[start:i+1], "\n")
			return t.slice(m[1], len(t.value))
		}
		for name == "RUN" && i+1 < len(lines) {
			end := openHeredoc(instruction())
			if end == "" {
				break
			}
			for i++; i+1 < len(lines) && strings.TrimSpace(lines[i]) != end; {
				i++
			}
		}
		t := instruction()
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
			texts = append(texts, execForm(t.slice(len(runFlags.FindString(t.value)), len(t.value))))
		}
	}
	for i, arg := range args {
		args[i] = withoutArguments(arg, images)
	}
	return append(args, texts...)
}

// execForm reads a RUN instruction that is a JSON array, such as
// ["tool", "a b"]. Other instructions stay as they are.
func execForm(run text) text {
	source := strings.ReplaceAll(run.value, "\\\n", "  ")
	var values []string
	if json.Unmarshal([]byte(source), &values) != nil {
		return run
	}
	var exec text
	decoder := json.NewDecoder(strings.NewReader(source))
	_, _ = decoder.Token() // The opening bracket.
	for _, value := range values {
		start := int(decoder.InputOffset())
		_, _ = decoder.Token()
		argument := jsonString(source, start, value)
		start = len(exec.value)
		exec.words = append(exec.words, span{start, start + len(value)})
		exec.value += value + " "
		for _, at := range argument.at {
			exec.at = append(exec.at, run.at[at])
		}
	}
	exec.at = append(exec.at, run.at[len(run.value)])
	return exec
}

// jsonString locates the characters of the next JSON string from start.
func jsonString(source string, start int, value string) text {
	return decoded(source, start+strings.IndexByte(source[start:], '"')+1, value, true)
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
				texts = append(texts, jsonString(source, start, command))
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

// pinned returns the pins in each command of source, with its continuation
// lines joined.
func pinned(source text, file kind) []match {
	source = withoutComments(source, file)
	var found []match
	var command strings.Builder
	var at []int
	end := func() {
		for offset, pin := range pins(command.String(), file) {
			found = append(found, match{at[offset], pin})
		}
		command.Reset()
		at = nil
	}
	starts := lineStarts(source.value)
	for i, line := range strings.Split(source.value, "\n") {
		more := false
		if !comment.MatchString(line) {
			line, more = strings.CutSuffix(strings.TrimRight(line, " \t"), continuation(file))
			command.WriteString(line)
			at = append(at, source.at[starts[i]:starts[i]+len(line)]...)
		}
		if !more {
			end()
		}
	}
	end()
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
		start, end := max(m[2], m[4]), max(m[3], m[5])
		name := command[start:end]
		// A Makefile's own VERSION is the version it builds.
		if strings.EqualFold(name, "version") && (file == makefile || markup.MatchString(command[:start])) {
			continue
		}
		add(start, name+"="+command[m[6]:m[7]])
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
