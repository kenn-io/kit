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

// URL is Text for one argument, in which a prefix such as remote.origin.url=
// may precede the URL. From a URL that is not valid, everything up to the last @
// is hidden, because a password can hold any character.
func URL(text string) string {
	end := strings.LastIndex(text, "@")
	for start := 0; ; {
		next := strings.Index(text[start:], "://")
		if next < 0 || start+next > end {
			return Text(text)
		}
		start += next + len("://")
		if _, err := url.Parse("scheme://" + text[start:]); err != nil {
			return Text(text[:start]) + "xxxxx" + text[end:]
		}
	}
}
