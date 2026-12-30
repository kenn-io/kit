package textmatch

import (
	"bytes"

	"golang.org/x/text/cases"
)

// A streaming caller keeps an unfinished letter and rescans it with each
// piece. Stop waiting once the letter and its marks reach this many bytes.
const maxSegment = 1024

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
//
// If a letter and its marks reach at least 1 KiB and are still unfinished
// at the end of a non-final piece, Find moves past them. A match can then
// end inside the marks, a match across the split can be missed, and the
// remaining marks can match on their own.
func Find(text, query string, atEOF bool) (start, end, resume int) {
	needle := []byte(Fold(query))
	if len(needle) == 0 {
		return -1, 0, len(text)
	}
	fold := cases.Fold()
	// For long queries, avoid repeatedly searching a query-sized overlap.
	maxWindow := max(512, len(needle))
	// Start with two letters and one byte of lookahead, then double on misses.
	limit := 3
	tail := make([]byte, 0, 64)
	// Each folded byte points back to the start of its source segment.
	origins := make([]int, 0, 64)
	pos, long := 0, false
	for pos < len(text) {
		before := len(tail)
		rest := text[pos:]
		window := rest[:min(len(rest), limit)]
		run := asciiRun(window, atEOF && len(window) == len(rest))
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
				if len(rest) < maxSegment {
					break
				}
				part, n = next(rest, true, fold)
				if n < maxSegment {
					break
				}
				long = true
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
		// Only record offsets for ASCII bytes that survived trimming.
		for i := pos - (len(tail) - len(origins)); i < pos; i++ {
			origins = append(origins, i)
		}
	}
	if long {
		// Keeping a partial match would also keep the entire run of marks.
		return -1, 0, pos
	}
	for i := range tail {
		if bytes.HasPrefix(needle, tail[i:]) {
			return -1, 0, origins[i]
		}
	}
	return -1, 0, pos
}
