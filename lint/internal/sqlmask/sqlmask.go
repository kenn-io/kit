// Package sqlmask blanks SQL comments, string literals, and optionally quoted
// identifiers while preserving byte offsets and newlines.
package sqlmask

import "strings"

// Mask blanks comments and string literals with spaces. When maskIdentifiers
// is true, it also blanks quoted identifiers. Offsets and newlines are
// preserved, so positions map back to src.
func Mask(src string, maskIdentifiers bool) string {
	out := []byte(src)
	blank := func(from, to int) {
		for i := from; i < to && i < len(out); i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}
	for i := 0; i < len(src); {
		switch {
		case src[i] == '\'':
			if isEscapeString(src, i) {
				end := quotedEndEscape(src, i)
				blank(i-1, end)
				i = end
			} else {
				end := quotedEnd(src, i, '\'')
				blank(i, end)
				i = end
			}
		case src[i] == '$':
			delim, ok := dollarQuoteDelimiter(src, i)
			if !ok {
				i++
				continue
			}
			start := i + len(delim)
			end := strings.Index(src[start:], delim)
			if end < 0 {
				end = len(src)
			} else {
				end += start + len(delim)
			}
			blank(i, end)
			i = end
		case strings.HasPrefix(src[i:], "--"):
			end := strings.IndexByte(src[i:], '\n')
			if end < 0 {
				end = len(src) - i
			}
			blank(i, i+end)
			i += end
		case strings.HasPrefix(src[i:], "/*"):
			end, depth := i+2, 1
			for end < len(src) && depth > 0 {
				switch {
				case strings.HasPrefix(src[end:], "/*"):
					depth++
					end += 2
				case strings.HasPrefix(src[end:], "*/"):
					depth--
					end += 2
				default:
					end++
				}
			}
			blank(i, end)
			i = end
		case src[i] == '"' || src[i] == '`' || src[i] == '[':
			closing := src[i]
			if closing == '[' {
				closing = ']'
			}
			end := quotedEnd(src, i, closing)
			if maskIdentifiers {
				blank(i, end)
			}
			i = end
		default:
			i++
		}
	}
	return string(out)
}

// MatchParen returns the index of the parenthesis closing the one at open in
// SQL whose comments, strings, and quoted identifiers have already been
// masked, or -1.
func MatchParen(src string, open int) int {
	depth := 0
	for i := open; i < len(src); i++ {
		switch src[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func isEscapeString(src string, quoteIdx int) bool {
	if quoteIdx == 0 {
		return false
	}
	prefix := src[quoteIdx-1]
	if prefix != 'E' && prefix != 'e' {
		return false
	}
	if quoteIdx == 1 {
		return true
	}
	prev := src[quoteIdx-2]
	return !isASCIIAlpha(prev) && prev != '_' && prev != '$' && (prev < '0' || prev > '9')
}

func quotedEndEscape(src string, start int) int {
	for i := start + 1; i < len(src); i++ {
		switch src[i] {
		case '\\':
			i++
		case '\'':
			if i+1 < len(src) && src[i+1] == '\'' {
				i++
				continue
			}
			return i + 1
		}
	}
	return len(src)
}

func quotedEnd(src string, start int, closing byte) int {
	for i := start + 1; i < len(src); i++ {
		if src[i] != closing {
			continue
		}
		if i+1 < len(src) && src[i+1] == closing {
			i++
			continue
		}
		return i + 1
	}
	return len(src)
}

func dollarQuoteDelimiter(src string, start int) (string, bool) {
	if start+1 >= len(src) {
		return "", false
	}
	if src[start+1] == '$' {
		return "$$", true
	}
	if c := src[start+1]; !isASCIIAlpha(c) && c != '_' {
		return "", false
	}
	for i := start + 2; i < len(src); i++ {
		switch c := src[i]; {
		case c == '$':
			return src[start : i+1], true
		case isASCIIAlpha(c) || c == '_' || c >= '0' && c <= '9':
		default:
			return "", false
		}
	}
	return "", false
}

func isASCIIAlpha(c byte) bool {
	return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
}
