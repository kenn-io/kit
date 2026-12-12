package agenthook

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/pattern"
	"mvdan.cc/sh/v3/syntax"
)

// posixHookWords returns a literal executable followed by each argument's
// value. An argument the shell would expand keeps its source text, prefixed
// with NUL so it never equals a literal value, and is never evaluated.
func posixHookWords(command string) ([]string, error) {
	parsed, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return nil, fmt.Errorf("parse hook command: %w", err)
	}
	if len(parsed.Stmts) != 1 {
		return nil, errors.New("hook command requires shell interpretation")
	}
	stmt := parsed.Stmts[0]
	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok || len(call.Assigns) > 0 || len(call.Args) == 0 || stmt.Background || stmt.Coprocess || stmt.Disown || stmt.Negated || len(stmt.Redirs) > 0 {
		return nil, errors.New("hook command requires shell interpretation")
	}
	words := make([]string, len(call.Args))
	for i, word := range call.Args {
		value, ok := posixLiteral(word)
		if !ok && i == 0 {
			return nil, errors.New("hook command requires shell interpretation")
		}
		if !ok {
			value = "\x00" + command[word.Pos().Offset():word.End().Offset()]
		}
		words[i] = value
	}
	return words, nil
}

// posixLiteralText returns the quote-resolved literal words of every simple
// command in command, for compound commands that posixHookWords leaves to the
// shell. A word the shell expands becomes a NUL and each command starts after
// one, so no marker spans them.
func posixLiteralText(command string) (string, error) {
	parsed, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil {
		return "", fmt.Errorf("parse hook command: %w", err)
	}
	var calls []string
	syntax.Walk(parsed, func(node syntax.Node) bool {
		if call, ok := node.(*syntax.CallExpr); ok {
			words := make([]string, len(call.Args))
			for i, word := range call.Args {
				if words[i], ok = posixLiteral(word); !ok {
					words[i] = "\x00"
				}
			}
			calls = append(calls, strings.Join(words, " "))
		}
		return true
	})
	return strings.Join(calls, "\x00"), nil
}

// literalField is a command and the parser that resolves its quoting.
type literalField struct {
	parse   func(string) (string, error)
	command string
}

// literalFields joins each field's literal text, which is separated by NULs so
// no marker spans two commands.
func literalFields(fields ...literalField) string {
	parts := make([]string, len(fields))
	for i, field := range fields {
		if text, err := field.parse(field.command); field.command != "" && err == nil {
			parts[i] = text
		}
	}
	return strings.Join(parts, "\x00")
}

// powerShellLiteralText resolves the quoting of a PowerShell command line. A
// word PowerShell expands becomes a NUL, and so does each separator, so no
// marker spans them.
func powerShellLiteralText(command string) (string, error) {
	var out, word strings.Builder
	started, dynamic := false, false
	flush := func() {
		if !started {
			return
		}
		if dynamic {
			out.WriteByte(0)
		} else {
			out.WriteString(word.String())
		}
		word.Reset()
		started, dynamic = false, false
	}
	for i := 0; i < len(command); i++ {
		switch char := command[i]; {
		case char == '\'':
			started = true
			end := i + 1
			for ; end < len(command); end++ {
				if command[end] != '\'' {
					word.WriteByte(command[end])
				} else if end+1 < len(command) && command[end+1] == '\'' {
					word.WriteByte('\'')
					end++
				} else {
					break
				}
			}
			if end >= len(command) {
				return "", errors.New("hook command has an unterminated quote")
			}
			i = end
		case char == '"':
			started = true
			end := i + 1
			for ; end < len(command); end++ {
				if command[end] == '`' {
					word.WriteByte('`')
					end++
					if end < len(command) {
						word.WriteByte(command[end])
					}
				} else if command[end] != '"' {
					word.WriteByte(command[end])
				} else if end+1 < len(command) && command[end+1] == '"' {
					word.WriteByte('"')
					end++
				} else {
					break
				}
			}
			if end >= len(command) {
				return "", errors.New("hook command has an unterminated quote")
			}
			dynamic = dynamic || strings.ContainsAny(command[i+1:end], "$`")
			i = end
		case char == '<' && strings.HasPrefix(command[i:], "<#"):
			end := strings.Index(command[i+2:], "#>")
			if end < 0 {
				return "", errors.New("hook command has an unterminated block comment")
			}
			flush()
			out.WriteByte(0)
			i += end + 3
		case char == '#' && !started:
			for i < len(command) && command[i] != '\n' {
				i++
			}
			i--
		case char == ' ' || char == '\t':
			if started {
				flush()
				out.WriteByte(' ')
			}
		case char == '`':
			started, dynamic = true, true
			i++
		case char == '$':
			started, dynamic = true, true
		case strings.IndexByte(";|&<>(){},@\r\n", char) >= 0:
			flush()
			out.WriteByte(0)
		default:
			started = true
			word.WriteByte(char)
		}
	}
	flush()
	return out.String(), nil
}

// windowsHost reports whether commands run on Windows; tests override it.
var windowsHost = runtime.GOOS == "windows"

// windowsHookWords splits a Windows command line by the CommandLineToArgvW
// rules, refusing cmd.exe syntax. The first word ends at a space unless quoted
// and keeps backslashes literal.
func windowsHookWords(command string) ([]string, error) {
	for i, part := range strings.Split(command, `"`) {
		if strings.ContainsAny(part, "%!\r\n") || (i%2 == 0 && strings.ContainsAny(part, "&|<>^()")) {
			return nil, errors.New("hook command requires shell interpretation")
		}
	}
	var words []string
	var word strings.Builder
	started, quoted := false, false
	for i := 0; i < len(command); i++ {
		switch char := command[i]; {
		case char == '\\' && len(words) > 0:
			end := i
			for end < len(command) && command[end] == '\\' {
				end++
			}
			if end < len(command) && command[end] == '"' {
				word.WriteString(strings.Repeat(`\`, (end-i)/2))
				if (end-i)%2 == 1 {
					word.WriteByte('"')
					end++
				}
			} else {
				word.WriteString(command[i:end])
			}
			i, started = end-1, true
		case char == '"':
			quoted, started = !quoted, true
		case (char == ' ' || char == '\t') && !quoted:
			if started {
				words = append(words, word.String())
				word.Reset()
				started = false
			}
		default:
			word.WriteByte(char)
			started = true
		}
	}
	if quoted {
		return nil, errors.New("hook command has an unterminated quote")
	}
	if started {
		words = append(words, word.String())
	}
	return words, nil
}

// nativeHookWords splits a command the harness runs through the host's own
// shell: a command line on Windows, POSIX elsewhere.
func nativeHookWords(command string) ([]string, error) {
	if windowsHost {
		return windowsHookWords(command)
	}
	return posixHookWords(command)
}

func nativeLiteralText(command string) (string, error) {
	if !windowsHost {
		return posixLiteralText(command)
	}
	words, err := windowsHookWords(command)
	return strings.Join(words, " "), err
}

// agyHookWords splits an Antigravity command, which Windows passes to cmd.exe.
// https://antigravity.google/releases?tab=cli&version=1.5.8
func agyHookWords(command string) ([]string, error) {
	if windowsHost {
		return windowsHookWords(strings.TrimSpace(command))
	}
	return posixHookWords(command)
}

// executableName returns an executable's file name without its directory. A
// Windows command also drops its extension and folds case, since Windows runs
// "Tool.EXE" and "tool" as one command.
func executableName(path string, windows bool) string {
	if !windows {
		return path[strings.LastIndexByte(path, '/')+1:]
	}
	name := path[strings.LastIndexAny(path, `/\`)+1:]
	ext := filepath.Ext(name)
	if slices.Contains([]string{".exe", ".cmd", ".bat", ".com"}, strings.ToLower(ext)) {
		name = strings.TrimSuffix(name, ext)
	}
	return strings.ToLower(name)
}

func posixLiteral(word *syntax.Word) (string, bool) {
	literal := true
	syntax.SplitBraces(word)
	syntax.Walk(word, func(node syntax.Node) bool {
		switch node.(type) {
		case *syntax.Word, *syntax.Lit, *syntax.SglQuoted, *syntax.DblQuoted, nil:
			return true
		default:
			literal = false
			return false
		}
	})
	for i, part := range word.Parts {
		if text, ok := part.(*syntax.Lit); ok && (pattern.HasMeta(text.Value, 0) || (i == 0 && strings.HasPrefix(text.Value, "~"))) {
			literal = false
		}
	}
	if !literal {
		return "", false
	}
	fields, err := expand.Fields(nil, word)
	if err != nil || len(fields) != 1 {
		return "", false
	}
	return fields[0], true
}
