package scriptpins

import (
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// hole stands for text that is known only at run time, such as $NAME.
const hole = "\x01"

// argument is one argument of a command, without its quotes and with a hole for
// each expansion.
type argument struct {
	text
	// start and end are offsets in the text that holds the command.
	start, end int
	// defaults are the values of expansions such as ${NAME:-value}.
	defaults []argument
}

// commandFunc receives a command. In a value, such as TOOL="npx tool", the
// words can also be a message.
type commandFunc func(source text, words []argument, value bool)

var (
	// templates are the expressions of GitHub Actions and mise.
	templates = regexp.MustCompile(`(?s)\$?\{\{.*?\}\}|\{%.*?%\}`)

	powershellTokens = tokens("`")
	shellTokens      = tokens(`\\`)

	makeAssignment = regexp.MustCompile(`^\s*(?:(?:export|override)\s+)*[\w.-]+\s*(?:!|\?|\+|:{1,3})?=`)
	recipePrefix   = regexp.MustCompile(`^\s*[@+-]*`)
)

// tokens matches a continued line, a comment, a quoted string, a separator,
// or a word.
func tokens(escape string) *regexp.Regexp {
	return regexp.MustCompile(`(?s)` + escape + `[ \t]*\n|#[^\n]*|"(?:[^"` + escape + `]|` + escape + `.)*"|'[^']*'|[;|&(){}\n]|[^\s;|&(){}"'#][^\s;|&(){}"']*`)
}

// visitCommands calls visit for each command in the source.
func visitCommands(source text, file kind, visit commandFunc) {
	switch {
	case source.name > 0:
		shellCommands(source.slice(source.name, len(source.value)), true, visit)
	case file == makefile:
		makeCommands(source, visit)
	case file == powershell:
		tokenCommands(source, powershellTokens, false, visit)
	default:
		shellCommands(source, false, visit)
	}
}

// shellCommands visits the commands of a shell script, and of the strings and
// here-documents that a shell in it runs.
func shellCommands(source text, value bool, visit commandFunc) {
	source.value = templates.ReplaceAllStringFunc(source.value, func(s string) string { return strings.Repeat(hole, len(s)) })
	var script *syntax.File
	var err error
	for _, variant := range []syntax.LangVariant{syntax.LangBash, syntax.LangZsh} {
		if script, err = syntax.NewParser(syntax.Variant(variant)).Parse(strings.NewReader(source.value), ""); err == nil {
			break
		}
	}
	if err != nil {
		// Another language, such as a PowerShell workflow step.
		tokenCommands(source, shellTokens, value, visit)
		return
	}
	syntax.Walk(script, func(node syntax.Node) bool {
		switch node := node.(type) {
		case *syntax.Stmt:
			for _, redirect := range node.Redirs {
				if redirect.Hdoc != nil && readsScript(source, node.Cmd) {
					shellCommands(source.slice(offsets(redirect.Hdoc)), false, visit)
				}
			}
		case *syntax.CallExpr:
			command(source, shellWords(source, node.Args), value, visit)
		case *syntax.Assign:
			if node.Value != nil {
				values(shellWord(source, node.Value), visit)
			}
			if node.Array != nil {
				var elements []*syntax.Word
				for _, element := range node.Array.Elems {
					if element.Value != nil {
						elements = append(elements, element.Value)
					}
				}
				command(source, shellWords(source, elements), false, visit)
			}
		case *syntax.CmdSubst:
			// The variable holds the text of $(...), not its output.
			return !value
		}
		return true
	})
}

// command visits one command, the scripts among its arguments, and the
// variables that it sets, unless it only prints or looks up names.
func command(source text, words []argument, value bool, visit commandFunc) {
	program := skipPrefixes(words)
	if len(program) == 0 || mentions(program) {
		return
	}
	visit(source, words, value)
	for i, w := range words {
		for _, d := range w.defaults {
			values(d, visit)
		}
		if m := setting.FindString(w.value); m != "" {
			shellCommands(w.slice(len(m), len(w.value)), true, visit)
		}
		if runsScript(words[:i]) {
			shellCommands(w.text, false, visit)
		}
	}
}

// values visits the commands in the value of a variable.
func values(w argument, visit commandFunc) {
	shellCommands(w.text, true, visit)
	for _, d := range w.defaults {
		values(d, visit)
	}
}

// readsScript reports whether a command runs its here-document. Without a
// command, as in a Dockerfile's RUN <<EOF, the here-document is the script.
func readsScript(source text, cmd syntax.Command) bool {
	if cmd == nil {
		return true
	}
	call, ok := cmd.(*syntax.CallExpr)
	return ok && hasShell(shellWords(source, call.Args))
}

func offsets(node syntax.Node) (start, end int) {
	return int(node.Pos().Offset()), int(node.End().Offset()) //nolint:gosec // Offsets fit in the file that was read.
}

func shellWords(source text, args []*syntax.Word) []argument {
	words := make([]argument, len(args))
	for i, arg := range args {
		words[i] = shellWord(source, arg)
	}
	return words
}

// shellWord removes quotes and escapes.
func shellWord(source text, arg *syntax.Word) argument {
	var w argument
	w.start, w.end = offsets(arg)
	add := func(from, to int) {
		w.value += source.value[from:to]
		w.at = append(w.at, source.at[from:to]...)
	}
	// literal copies text outside single quotes.
	literal := func(from, to int, quoted bool) {
		for ; from < to; from++ {
			if source.value[from] == '\\' && from+1 < to {
				if source.value[from+1] == '\n' {
					from++
					continue
				}
				if !quoted || strings.IndexByte("$`\"\\", source.value[from+1]) >= 0 {
					from++
				}
			}
			add(from, from+1)
		}
	}
	var parts func(list []syntax.WordPart, quoted bool)
	parts = func(list []syntax.WordPart, quoted bool) {
		for _, part := range list {
			from, to := offsets(part)
			switch part := part.(type) {
			case *syntax.Lit:
				literal(from, to, quoted)
				continue
			case *syntax.SglQuoted:
				add(from+strings.IndexByte(source.value[from:to], '\'')+1, to-1)
				continue
			case *syntax.DblQuoted:
				parts(part.Parts, true)
				continue
			case *syntax.ParamExp:
				if part.Exp != nil && part.Exp.Word != nil {
					switch part.Exp.Op {
					case syntax.DefaultUnset, syntax.DefaultUnsetOrNull, syntax.AssignUnset, syntax.AssignUnsetOrNull:
						w.defaults = append(w.defaults, shellWord(source, part.Exp.Word))
					default: // Other operators edit or check the value.
					}
				}
			}
			w.value += hole
			w.at = append(w.at, source.at[from])
		}
	}
	parts(arg.Parts, false)
	w.at = append(w.at, source.at[w.end])
	if len(arg.Parts) == 1 {
		switch arg.Parts[0].(type) {
		case *syntax.SglQuoted, *syntax.DblQuoted:
			w.start += strings.IndexAny(source.value[w.start:w.end], `"'`) + 1
			w.end--
		}
	}
	return w
}

// tokenCommands splits text without a parser for its language into commands.
// It does not look inside strings, except for the value of a variable.
func tokenCommands(source text, token *regexp.Regexp, value bool, visit commandFunc) {
	var words []argument
	end := func() {
		command(source, words, value, visit)
		words = nil
	}
	for _, m := range token.FindAllStringIndex(source.value, -1) {
		w := argument{start: m[0], end: m[1]}
		first := source.value[m[0]]
		quoted := first == '"' || first == '\''
		switch {
		case first == '#', m[1]-m[0] > 1 && source.value[m[1]-1] == '\n':
			continue
		case strings.IndexByte(";|&(){}\n", first) >= 0:
			end()
			continue
		case quoted:
			w.start++
			w.end--
		}
		w.text = source.slice(w.start, w.end)
		if quoted && len(words) > 0 && words[len(words)-1].value == "=" {
			values(w, visit)
		}
		words = append(words, w)
	}
	end()
}

// makeCommands visits the recipes, variables, and $(shell ...) calls of a
// Makefile.
func makeCommands(source text, visit commandFunc) {
	define := false
	lines := strings.SplitAfter(source.value, "\n")
	for i, start := 0, 0; i < len(lines); i++ {
		end := start + len(lines[i])
		for strings.HasSuffix(strings.TrimRight(lines[i], " \t\n"), `\`) && i+1 < len(lines) {
			i++
			end += len(lines[i])
		}
		line := source.slice(start, end)
		start = end
		first, _, _ := strings.Cut(strings.TrimSpace(line.value), " ")
		switch {
		case strings.HasPrefix(first, "#"):
			continue
		case first == "define", first == "endef":
			define = first == "define"
			continue
		}
		line = expandMake(line, visit)
		if define || strings.HasPrefix(line.value, "\t") {
			shellCommands(line.slice(len(recipePrefix.FindString(line.value)), len(line.value)), false, visit)
		} else if name := makeAssignment.FindString(line.value); name != "" {
			// NAME != command runs its value.
			shellCommands(line.slice(len(name), len(line.value)), !strings.HasSuffix(name, "!="), visit)
		}
	}
}

// expandMake visits the commands in Make's own $(...) calls, which Make runs
// before the shell sees the line, and leaves holes for them. $$ is the shell's
// dollar sign.
func expandMake(line text, visit commandFunc) text {
	out := []byte(line.value)
	fill := func(from, to int) { copy(out[from:to], strings.Repeat(hole, to-from)) }
	for i := 0; i+1 < len(out); i++ {
		if out[i] != '$' {
			continue
		}
		end := i + 2
		switch out[i+1] {
		case '$':
			fill(i, i+1)
			i++
			continue
		case '(', '{':
			closing := map[byte]byte{'(': ')', '{': '}'}[out[i+1]]
			for depth := 1; depth > 0 && end < len(out); end++ {
				switch out[end] {
				case out[i+1]:
					depth++
				case closing:
					depth--
				}
			}
			body := expandMake(line.slice(i+2, max(i+2, end-1)), visit)
			name, _, _ := strings.Cut(body.value, " ")
			arguments := body.slice(min(len(name)+1, len(body.value)), len(body.value))
			switch name {
			case "shell":
				shellCommands(arguments, false, visit)
			case "info", "warning", "error":
			default:
				from := 0
				for argument := range strings.SplitSeq(arguments.value, ",") {
					shellCommands(arguments.slice(from, from+len(argument)), true, visit)
					from += len(argument) + 1
				}
			}
		}
		fill(i, end)
		i = end - 1
	}
	return text{value: string(out), at: line.at}
}
