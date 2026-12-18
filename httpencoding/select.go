// Package httpencoding negotiates HTTP response compression.
package httpencoding

import (
	"net/http"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// Select returns the supported compression coding with the highest positive
// Accept-Encoding weight, breaking ties in caller order. It returns "" if the
// header is absent or empty, no coding qualifies, or identity has a higher
// explicit weight. An empty result does not imply that identity is acceptable.
//
// Coding names match case-insensitively. The highest valid weight wins for
// duplicates. An entry with a malformed weight counts as zero and, like any
// explicit entry, takes precedence over the wildcard.
func Select(h http.Header, supported ...string) string {
	// Keep only the caller's codings. A missing weight can inherit "*",
	// while an explicit zero cannot.
	weights := map[string]int{"*": 0, "identity": 0}
	for _, coding := range supported {
		weights[strings.ToLower(coding)] = -1
	}
	for _, line := range h.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(line, ",") {
			name, param, weighted := strings.Cut(item, ";")
			name = strings.Trim(name, " \t")
			if !httpguts.ValidHeaderFieldName(name) { // HTTP token
				continue
			}
			name = strings.ToLower(name)
			previous, known := weights[name]
			if !known {
				continue
			}
			q := 1000
			if weighted {
				q = quality(strings.Trim(param, " \t"))
			}
			weights[name] = max(previous, q)
		}
	}

	var selected string
	best := 0
	for _, coding := range supported {
		name := strings.ToLower(coding)
		if name == "identity" || name == "*" {
			continue
		}
		q := weights[name]
		if q < 0 {
			q = weights["*"]
		}
		if q > best {
			selected, best = coding, q
		}
	}
	if weights["identity"] > best {
		return ""
	}
	return selected
}

// quality parses an RFC 9110 §12.4.2 weight in thousandths.
func quality(param string) int {
	key, value, ok := strings.Cut(param, "=")
	if !ok || !strings.EqualFold(key, "q") {
		return 0
	}
	whole, fraction, _ := strings.Cut(value, ".")
	if (whole != "0" && whole != "1") || len(fraction) > 3 {
		return 0
	}
	q := int(whole[0]-'0') * 1000
	scale := 100
	for _, digit := range fraction {
		if digit < '0' || digit > '9' {
			return 0
		}
		q += int(digit-'0') * scale
		scale /= 10
	}
	if q > 1000 {
		return 0
	}
	return q
}
