// Package fuzzy compares individual tokens supplied by the caller.
package fuzzy

import "unicode/utf8"

// OneEdit reports whether two valid UTF-8 strings differ by exactly one
// rune insertion, deletion, substitution, or adjacent transposition. Equal
// strings do not match. A non-nil editable predicate must allow every rune
// touched by the edit, not the unchanged prefix or suffix.
//
// Callers normalize and bound tokens before comparison. OneEdit uses
// constant extra space and linear time, excluding the predicate.
func OneEdit(left, right string, editable func(rune) bool) bool {
	if len(left)-len(right) > utf8.UTFMax || len(right)-len(left) > utf8.UTFMax ||
		left == right || !utf8.ValidString(left) || !utf8.ValidString(right) {
		return false
	}

	// Skip whole runes: different characters can share leading bytes.
	for left != "" && right != "" {
		a, n := utf8.DecodeRuneInString(left)
		b, m := utf8.DecodeRuneInString(right)
		if a != b {
			break
		}
		left, right = left[n:], right[m:]
	}

	// At the first difference, removing a single extra rune leaves
	// identical tails. This also covers an edit at the end of a token.
	a, n := utf8.DecodeRuneInString(left)
	b, m := utf8.DecodeRuneInString(right)
	switch {
	case left[n:] == right:
		return editable == nil || editable(a)
	case right[m:] == left:
		return editable == nil || editable(b)
	}
	if n == 0 || m == 0 {
		return false
	}

	x, y := left[n:], right[m:]
	if x != y {
		// The only remaining possibility is a swap of the two runes.
		nextA, i := utf8.DecodeRuneInString(x)
		nextB, j := utf8.DecodeRuneInString(y)
		if i == 0 || j == 0 || nextA != b || nextB != a || x[i:] != y[j:] {
			return false
		}
	}
	return editable == nil || editable(a) && editable(b)
}
