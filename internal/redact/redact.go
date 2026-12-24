// Package redact hides credentials in text that ends up in errors and logs.
package redact

import (
	"net/url"
	"regexp"
	"strings"
)

var (
	userInfo = regexp.MustCompile(`://[^\s/?#]*@`)
	// Git puts quotes around a URL, which can contain spaces when it is not valid.
	// The word with the last quote of the line ends the match, because a password
	// can hold quotes.
	urlWord = regexp.MustCompile(`'[^'\n]*://[^\n]*'\S*|\S+://\S+`)
)

// Text returns text with the user part of every URL in it replaced.
func Text(text string) string {
	return urlWord.ReplaceAllStringFunc(text, URL)
}

// URL returns one argument or word with the user part of the URLs in it
// replaced. A prefix such as remote.origin.url= may precede a URL. A token can
// stand in either half of the user part, so neither is kept. From a URL that is
// not valid, everything up to the last @ is hidden, because a password can hold
// any character.
func URL(text string) string {
	mask := func(text string) string { return userInfo.ReplaceAllString(text, "://xxxxx@") }
	end := strings.LastIndex(text, "@")
	for start := 0; ; {
		next := strings.Index(text[start:], "://")
		if next < 0 || start+next > end {
			return mask(text)
		}
		start += next + len("://")
		if _, err := url.Parse("scheme://" + text[start:]); err != nil {
			return mask(text[:start]) + "xxxxx" + text[end:]
		}
	}
}
