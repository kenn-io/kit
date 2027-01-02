package scriptpins

import (
	"iter"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// hole stands for text that is known only at run time, such as $NAME.
const hole = "\x01"

var (
	// templates are the expressions of GitHub Actions and mise.
	templates = regexp.MustCompile(`(?s)\$?\{\{.*?\}\}|\{%.*?%\}`)

	powershellTokens = tokens("`")
	shellTokens      = tokens(`\\`)

	recipePrefix = regexp.MustCompile(`^\s*[@+-]*`)
	makeComment  = regexp.MustCompile(`(?s)(?:^|[^\\])(#.*)`)
)

// tokens matches a continued line, a comment, a quoted string, a separator,
// or a word, for text without a parser.
func tokens(escape string) *regexp.Regexp {
	return regexp.MustCompile(`(?s)` + escape + `[ \t]*\n|#[^\n]*|"(?:[^"` + escape + `]|` + escape + `.)*"|'[^']*'|[;|&(){}\n]|[^\s;|&(){}"'#][^\s;|&(){}"']*`)
}

// parseShell parses a script, and returns the text that the offsets of the
// result refer to, with a hole for each template. The result is nil if the
// script is in another language.
func parseShell(source text) (*syntax.File, text) {
	source.value = templates.ReplaceAllStringFunc(source.value, func(s string) string { return strings.Repeat(hole, len(s)) })
	for _, variant := range []syntax.LangVariant{syntax.LangBash, syntax.LangZsh} {
		script, err := syntax.NewParser(syntax.Variant(variant), syntax.KeepComments(true)).Parse(strings.NewReader(source.value), "")
		if err == nil {
			return script, source
		}
	}
	return nil, source
}

func offsets(node syntax.Node) (start, end int) {
	return int(node.Pos().Offset()), int(node.End().Offset()) //nolint:gosec // Offsets fit in the file that was read.
}

// makeLine is a line of a Makefile, with its continuation lines.
type makeLine struct {
	start, end int
	// recipe reports a line that a shell runs.
	recipe bool
}

// makeLines splits a Makefile. It leaves out whole-line comments.
func makeLines(source string) iter.Seq[makeLine] {
	return func(yield func(makeLine) bool) {
		define := false
		lines := strings.SplitAfter(source, "\n")
		for i, start := 0, 0; i < len(lines); i++ {
			line := makeLine{start: start, end: start + len(lines[i])}
			first, _, _ := strings.Cut(strings.TrimSpace(lines[i]), " ")
			for strings.HasSuffix(strings.TrimRight(lines[i], " \t\n"), `\`) && i+1 < len(lines) {
				i++
				line.end += len(lines[i])
			}
			start = line.end
			switch {
			case strings.HasPrefix(first, "#"):
				continue
			case first == "define", first == "endef":
				define = first == "define"
				continue
			}
			line.recipe = define || source[line.start:line.end] != "" && source[line.start] == '\t'
			if !yield(line) {
				return
			}
		}
	}
}

// withoutComments blanks the comments in a text. The value of a variable has
// none.
func withoutComments(source text, file kind) text {
	if source.name > 0 {
		return source
	}
	out := []byte(source.value)
	blank := func(from, to int) {
		for ; from < to; from++ {
			if out[from] != '\n' {
				out[from] = ' '
			}
		}
	}
	commands := func(from, to int, token *regexp.Regexp) {
		if token == shellTokens {
			if script, _ := parseShell(source.slice(from, to)); script != nil {
				for node := range syntax.Preorder(script) {
					if comment, ok := node.(*syntax.Comment); ok {
						start, end := offsets(comment)
						blank(from+start, from+end)
					}
				}
				return
			}
		}
		for _, m := range token.FindAllStringIndex(source.value[from:to], -1) {
			if source.value[from+m[0]] == '#' {
				blank(from+m[0], from+m[1])
			}
		}
	}
	switch file {
	case makefile:
		for line := range makeLines(source.value) {
			value := source.value[line.start:line.end]
			if line.recipe {
				commands(line.start+len(recipePrefix.FindString(value)), line.end, shellTokens)
			} else if m := makeComment.FindStringSubmatchIndex(value); m != nil {
				blank(line.start+m[2], line.end)
			}
		}
	case powershell:
		commands(0, len(out), powershellTokens)
	default:
		commands(0, len(out), shellTokens)
	}
	source.value = string(out)
	return source
}
