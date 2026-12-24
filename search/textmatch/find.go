package textmatch

import (
	"bytes"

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
	tail := make([]byte, 0, 64)
	// Each folded byte points back to the start of its source segment.
	origins := make([]int, 0, 64)
	pos := 0
	for pos < len(text) {
		part, n := next(text[pos:], atEOF, fold)
		tail = append(tail, part...)
		for range len(part) {
			origins = append(origins, pos)
		}
		pos += n
		// Search in batches so we only shift the unmatched suffix once per batch.
		if n != 0 && pos < len(text) && len(tail) < 2*len(needle) {
			continue
		}
		if i := bytes.Index(tail, needle); i >= 0 {
			// Include the entire last segment even if only part of it matched.
			for j := i + len(needle); j < len(origins); j++ {
				if origins[j] != origins[j-1] {
					return origins[i], origins[j], origins[j]
				}
			}
			return origins[i], pos, pos
		}
		// Only a suffix shorter than the query can still match.
		if len(tail) < len(needle) {
			break
		}
		drop := len(tail) - len(needle) + 1
		tail = tail[:copy(tail, tail[drop:])]
		origins = origins[:copy(origins, origins[drop:])]
		if n == 0 {
			break
		}
	}
	for i := range tail {
		if bytes.HasPrefix(needle, tail[i:]) {
			return -1, 0, origins[i]
		}
	}
	return -1, 0, pos
}
