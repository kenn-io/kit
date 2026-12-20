package agenthook

import (
	"errors"
	"strings"
	"unicode/utf8"
)

func isPowerShellSingleQuote(r rune) bool {
	return r == '\'' || (r >= '\u2018' && r <= '\u201b')
}

func isPowerShellDoubleQuote(r rune) bool {
	return r == '"' || (r >= '\u201c' && r <= '\u201e')
}

// powerShellHookWords accepts literal words without evaluating shell syntax.
func powerShellHookWords(command string) ([]string, error) {
	const shellSyntax = "$`\";|&<>(){}@,#\r\n"
	fail := func() ([]string, error) {
		return nil, errors.New("hook command requires shell interpretation")
	}
	command = strings.TrimLeft(command, " \t")
	called := strings.HasPrefix(command, "& ") || strings.HasPrefix(command, "&\t")
	if called {
		command = strings.TrimLeft(command[1:], " \t")
	}
	// PowerShell runs a quoted executable only after the & call operator.
	if first, _ := utf8.DecodeRuneInString(command); !called && (isPowerShellSingleQuote(first) || isPowerShellDoubleQuote(first)) {
		return fail()
	}
	var words []string
	for len(command) > 0 {
		var word strings.Builder
		started := false
		for len(command) > 0 && command[0] != ' ' && command[0] != '\t' {
			r, size := utf8.DecodeRuneInString(command)
			if r == '"' {
				// A double-quoted word is literal unless it holds $, a
				// backtick, a Unicode double quote, or an escaped quote.
				end := strings.IndexByte(command[1:], '"')
				if end < 0 || strings.ContainsAny(command[1:end+1], "$`\u201c\u201d\u201e") {
					return fail()
				}
				if next, _ := utf8.DecodeRuneInString(command[end+2:]); isPowerShellDoubleQuote(next) {
					return fail()
				}
				started = true
				word.WriteString(command[1 : end+1])
				command = command[end+2:]
				continue
			}
			if isPowerShellDoubleQuote(r) {
				return fail()
			}
			if isPowerShellSingleQuote(r) {
				started = true
				command = command[size:]
				closed := false
				for len(command) > 0 {
					nr, nsize := utf8.DecodeRuneInString(command)
					if isPowerShellSingleQuote(nr) {
						command = command[nsize:]
						if len(command) > 0 {
							pr, psize := utf8.DecodeRuneInString(command)
							if isPowerShellSingleQuote(pr) {
								word.WriteRune(pr)
								command = command[psize:]
								continue
							}
						}
						closed = true
						break
					}
					word.WriteRune(nr)
					command = command[nsize:]
				}
				if !closed {
					return fail()
				}
				continue
			}
			if strings.ContainsRune(shellSyntax, r) || (!started && r == '~') {
				return fail()
			}
			started = true
			word.WriteRune(r)
			command = command[size:]
		}
		words = append(words, word.String())
		command = strings.TrimLeft(command, " \t")
	}
	if len(words) == 0 || words[0] == "" {
		return fail()
	}
	return words, nil
}
