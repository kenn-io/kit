package textmatch

import (
	"bytes"
	"unicode/utf8"

	"golang.org/x/text/cases"
)

// Find returns the first match of query as the half-open byte range
// text[start:end]. The range covers whole letters with their accents, even
// when only part of a letter matched: s in "Maß" returns the range of ß.
// On a miss, and for an empty query, start is -1 and end is meaningless.
//
// To search text that arrives in pieces, set atEOF only on the last one.
// Until then Find leaves the final letter unread, because its accent may be in
// the next piece. Keep text[resume:], append the next piece, and call Find
// again. Offsets are relative to the text passed in that call. After a match
// resume is end, which is where to look for the next one.
func Find(text, query string, atEOF bool) (start, end, resume int) {
	needle := []byte(Fold(query))
	if len(needle) == 0 {
		return -1, 0, len(text)
	}
	fold := cases.Fold()
	// Double the window as we scan so nearby matches need little lookahead.
	const batch = 512
	// For long queries, avoid repeatedly searching a query-sized overlap.
	maxWindow := max(batch, len(needle))
	limit := 16
	tail := make([]byte, 0, batch+64)
	// Each folded byte points back to the start of its source segment.
	origins := make([]int, 0, 64)
	pos := 0
	for pos < len(text) {
		before := len(tail)
		rest := text[pos:]
		run := 0
		if rest[0] < utf8.RuneSelf {
			window := rest[:min(len(rest), limit)]
			run = asciiRun(window, atEOF && len(window) == len(rest))
		}
		if run > 0 {
			if run == limit-1 {
				limit = min(2*limit, maxWindow)
			}
			tail = append(tail, rest[:run]...)
			added := tail[before:]
			for i, b := range added {
				added[i] = lowerASCII(b)
			}
			pos += run
		} else {
			part, n := next(rest, atEOF, fold)
			if n == 0 {
				break
			}
			tail = append(tail, part...)
			for range len(part) {
				origins = append(origins, pos)
			}
			pos += n
		}
		// Only matches ending in the new bytes haven't been searched for.
		from := max(0, before-len(needle)+1)
		if i := bytes.Index(tail[from:], needle); i >= 0 {
			hit := from + i
			end = pos
			if run > 0 {
				// Each trailing ASCII byte corresponds to one input byte.
				end -= len(tail) - (hit + len(needle))
				if hit >= before {
					return end - len(needle), end, end
				}
			}
			return origins[hit], end, end
		}
		// Trimming at twice the query's length copies each byte at most once.
		if len(tail) >= 2*len(needle) {
			drop := len(tail) - len(needle) + 1
			tail = tail[:copy(tail, tail[drop:])]
			origins = origins[:copy(origins, origins[min(drop, len(origins)):])]
		}
		if run == 0 {
			continue
		}
		// Only record offsets for ASCII bytes that survived trimming.
		for i := pos - (len(tail) - len(origins)); i < pos; i++ {
			origins = append(origins, i)
		}
	}
	for i := range tail {
		if bytes.HasPrefix(needle, tail[i:]) {
			return -1, 0, origins[i]
		}
	}
	return -1, 0, pos
}
