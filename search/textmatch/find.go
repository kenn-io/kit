package textmatch

import (
	"strings"

	"golang.org/x/text/cases"
)

// Find returns the first match as a half-open byte range in text.
// A miss (including an empty query) returns start = -1. To continue,
// keep text[resume:], append the next piece, and set atEOF on the last
// piece. After a match resume is end. Ranges include the entire original
// letter even when only part of its folded form matched.
func Find(text, query string, atEOF bool) (start, end, resume int) {
	needle := Fold(query)
	if needle == "" {
		return -1, 0, len(text)
	}
	fold := cases.Fold()
	var tail []byte
	// Each folded byte points back to the start of its source segment.
	var origins []int
	pos := 0
	for pos < len(text) {
		part, n := next(text[pos:], atEOF, fold)
		if n == 0 {
			break
		}
		tail = append(tail, part...)
		for range len(part) {
			origins = append(origins, pos)
		}
		pos += n
		if len(tail) < len(needle) {
			continue
		}
		if i := strings.Index(string(tail), needle); i >= 0 {
			return origins[i], pos, pos
		}
		// Only a suffix shorter than the query can still match.
		drop := len(tail) - len(needle) + 1
		tail = tail[drop:]
		origins = origins[drop:]
	}
	for i := range tail {
		if strings.HasPrefix(needle, string(tail[i:])) {
			return -1, 0, origins[i]
		}
	}
	return -1, 0, pos
}
