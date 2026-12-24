package textmatch

import (
	"bytes"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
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
	cache := make(map[rune]segment)
	var current segment
	var tail []byte
	// Each folded byte points back to the start of its source segment.
	origins := []int{}
	pos := 0
	for pos < len(text) {
		part, n, following := cachedNext(text[pos:], atEOF, fold, cache, current)
		current = following
		tail = append(tail, part...)
		for range len(part) {
			origins = append(origins, pos)
		}
		pos += n
		// Search in batches so we only shift the unmatched suffix once per batch.
		if n != 0 && pos < len(text) && len(tail) < len(needle)+256 {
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

type segment struct {
	part     string
	boundary bool
}

// Cache single-rune folds and carry the lookahead into the next call.
// Reuse a fold only when the next rune starts a new NFC segment and
// isn't a mark that next would attach to this one.
func cachedNext(s string, eof bool, fold cases.Caser, cache map[rune]segment, current segment) (string, int, segment) {
	r, n := utf8.DecodeRuneInString(s)
	after, _ := utf8.DecodeRuneInString(s[n:])
	following := cache[after]
	if current.part != "" && following.boundary {
		return current.part, n, following
	}
	part, size := next(s, eof, fold)
	if size != n || r == utf8.RuneError {
		return part, size, segment{}
	}
	cache[r] = segment{part, norm.NFC.PropertiesString(s).BoundaryBefore() && !unicode.Is(unicode.M, r)}
	return part, size, following
}
