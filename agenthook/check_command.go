package agenthook

import (
	"errors"
	"fmt"
	"path/filepath"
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

// literalFields joins parse of each command that parses.
func literalFields(parse func(string) (string, error), commands ...string) string {
	var parts []string
	for _, command := range commands {
		if text, err := parse(command); err == nil && text != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\x00")
}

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

// executableName returns an executable's file name without its directory. A
// Windows command also drops its extension and folds case, since Windows runs
// "Tool.EXE" and "tool" as one command.
func executableName(path string, windows bool) string {
	name := path[strings.LastIndexAny(path, `/\`)+1:]
	if !windows {
		return name
	}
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
