package textmatch

import "golang.org/x/text/cases"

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
	needle := Fold(query)
	if len(needle) == 0 {
		return -1, 0, len(text)
	}
	fold := cases.Fold()
	// Knuth-Morris-Pratt reads each folded byte once, so a longer query doesn't
	// make the text slower to search.
	var short [64]int
	table := short[:]
	if 2*len(needle) > len(short) {
		table = make([]int, 2*len(needle))
	}
	// border[i] is the longest shorter prefix of needle that ends needle[:i+1].
	// origins is a ring of where each of the last len(needle) bytes came from:
	// the start of its source segment.
	border, origins := table[:len(needle)], table[len(needle):2*len(needle)]
	for i, k := 1, 0; i < len(needle); i++ {
		for k > 0 && needle[i] != needle[k] {
			k = border[k-1]
		}
		if needle[i] == needle[k] {
			k++
		}
		border[i] = k
	}
	// matched counts the bytes of needle that end the text read so far, and
	// slot is the oldest place in origins.
	matched, slot := 0, 0
	pos := 0
	for pos < len(text) {
		part, n := next(text[pos:], atEOF, fold)
		if n == 0 {
			break
		}
		for i := range len(part) {
			origins[slot] = pos
			if slot++; slot == len(needle) {
				slot = 0
			}
			for matched > 0 && part[i] != needle[matched] {
				matched = border[matched-1]
			}
			if part[i] == needle[matched] {
				matched++
			}
			if matched == len(needle) {
				return origins[slot], pos + n, pos + n
			}
		}
		pos += n
	}
	if matched > 0 {
		return -1, 0, origins[(slot-matched+len(needle))%len(needle)]
	}
	return -1, 0, pos
}
