// Package redact hides credentials in text that ends up in errors and logs.
package redact

import (
	"net/url"
	"strings"
)

// URL returns text with the user part of the URL in it replaced. A token can
// stand in either half of that part, so neither is kept. When text is no valid
// URL, everything up to the last @ is hidden, because a password can hold any
// character.
func URL(text string) string {
	start := strings.Index(text, "://")
	end := strings.LastIndex(text, "@")
	if start < 0 || end < start {
		return text
	}
	start += len("://")
	if u, err := url.Parse(text); err == nil {
		if u.User == nil {
			return text
		}
		end = start + len(u.User.String())
		if authority, _, _ := strings.Cut(text[start:], "/"); strings.Contains(authority, "@") {
			end = start + strings.LastIndex(authority, "@")
		}
	}
	return text[:start] + "xxxxx" + text[end:]
}
