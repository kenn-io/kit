// Package redact hides credentials in text that ends up in errors and logs.
package redact

import (
	"net/url"
	"strings"
)

// URL returns text with the user part of the URL in it replaced. A prefix such
// as remote.origin.url= may precede the URL. A token can stand in either half
// of the user part, so neither is kept. When the URL is not valid, everything
// up to the last @ is hidden, because a password can hold any character.
func URL(text string) string {
	separator := strings.Index(text, "://")
	end := strings.LastIndex(text, "@")
	if separator < 0 || end < separator {
		return text
	}
	scheme := strings.LastIndexFunc(text[:separator], func(r rune) bool {
		return !strings.ContainsRune("+-.", r) && (r < '0' || r > '9') && (r < 'A' || r > 'Z') && (r < 'a' || r > 'z')
	}) + 1
	start := separator + len("://")
	if u, err := url.Parse(text[scheme:]); err == nil {
		if u.User == nil {
			return text
		}
		authority, _, _ := strings.Cut(text[start:], "/")
		end = start + strings.LastIndex(authority, "@")
	}
	return text[:start] + "xxxxx" + text[end:]
}
