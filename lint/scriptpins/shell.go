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

	powershellTokens = tokens("`", `<#.*?#>|`)
	shellTokens      = tokens(`\\`, "")

	recipePrefix = regexp.MustCompile(`^\s*[@+-]*`)
	makeComment  = regexp.MustCompile(`(?s)(?:^|[^\\])(#.*)`)
	// inlineRecipe is the start of a rule such as "lint: ; command".
	inlineRecipe = regexp.MustCompile(`^[^#=;]*:[^#=;]*;`)
)

// tokens matches a continued line, a comment, a quoted string, a separator,
// or a word, for text without a parser.
func tokens(escape, blockComment string) *regexp.Regexp {
	return regexp.MustCompile(`(?s)` + escape + `[ \t]*\n|` + blockComment + `#[^\n]*|"(?:[^"` + escape + `]|` + escape + `.)*"|'[^']*'|[;|&(){}\n]|[^\s;|&(){}"'#][^\s;|&(){}"']*`)
}

// isComment reports whether tokens matched a comment.
func isComment(token string) bool {
	return token[0] == '#' || strings.HasPrefix(token, "<#")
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

// openHeredoc returns the delimiter of the first here-document in a command
// whose end is missing.
func openHeredoc(command text) string {
	script, command := parseShell(command)
	if script == nil {
		return ""
	}
	for node := range syntax.Preorder(script) {
		redirect, ok := node.(*syntax.Redirect)
		if ok && (redirect.Op == syntax.Hdoc || redirect.Op == syntax.DashHdoc) && !redirect.ClosePos.IsValid() {
			start, end := offsets(redirect.Word)
			return strings.Trim(command.value[start:end], `"'\`)
		}
	}
	return ""
}

// withoutArguments blanks the build arguments with these names.
func withoutArguments(arg text, names map[string]bool) text {
	out := []byte(arg.value)
	script, _ := parseShell(arg)
	if script == nil {
		return arg
	}
	syntax.Walk(script, func(node syntax.Node) bool {
		switch node.(type) {
		case *syntax.Assign, *syntax.Word:
			start, end := offsets(node)
			if name, _, _ := strings.Cut(arg.value[start:end], "="); names[name] {
				copy(out[start:end], strings.Repeat(" ", end-start))
			}
			return false
		}
		return true
	})
	arg.value = string(out)
	return arg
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

// makeLines splits a Makefile.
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
			case first == "define", first == "endef":
				define = first == "define"
				continue
			case define, strings.HasPrefix(source[line.start:], "\t"):
				line.recipe = true
			default:
				if head := len(inlineRecipe.FindString(source[line.start:line.end])); head > 0 {
					if !yield(makeLine{start: line.start, end: line.start + head}) {
						return
					}
					line.start += head
					line.recipe = true
				}
			}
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
	token := shellTokens
	if file == powershell {
		token = powershellTokens
	}
	commands := func(from, to int) {
		if file != powershell {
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
			if isComment(source.value[from+m[0] : from+m[1]]) {
				blank(from+m[0], from+m[1])
			}
		}
	}
	switch {
	case source.words != nil:
		for _, word := range source.words {
			commands(word.start, word.end)
		}
	case file == makefile:
		for line := range makeLines(source.value) {
			value := source.value[line.start:line.end]
			if line.recipe {
				commands(line.start+len(recipePrefix.FindString(value)), line.end)
			} else if m := makeComment.FindStringSubmatchIndex(value); m != nil {
				blank(line.start+m[2], line.end)
			}
		}
	default:
		commands(0, len(out))
	}
	source.value = string(out)
	return source
}
