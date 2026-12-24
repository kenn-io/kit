// Package redact hides credentials in text that ends up in errors and logs.
package redact

import (
	"net/url"
	"regexp"
	"strings"
)

var userInfo = regexp.MustCompile(`://[^\s/?#]*@`)

// Text returns text with the user part of every valid URL in it replaced. A
// token can stand in either half of that part, so neither is kept.
func Text(text string) string {
	return userInfo.ReplaceAllString(text, "://xxxxx@")
}

// URL is Text for one URL, which a prefix such as remote.origin.url= may
// precede. When the URL is not valid, everything up to the last @ is hidden,
// because a password can hold any character.
func URL(text string) string {
	text = Text(text)
	start, end := strings.LastIndex(text, "://"), strings.LastIndex(text, "@")
	if start < 0 || end < start {
		return text
	}
	start += len("://")
	if _, err := url.Parse("scheme://" + text[start:]); err == nil {
		return text
	}
	return text[:start] + "xxxxx" + text[end:]
}
