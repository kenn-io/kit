// Package redact hides credentials in text that ends up in errors and logs.
package redact

import "regexp"

var (
	userInfo = regexp.MustCompile(`(?s)://.*@`)
	// Git puts quotes around a URL, which can contain spaces when it is not valid.
	// The word with the last quote of the line ends the match, because a password
	// can hold quotes.
	urlWord = regexp.MustCompile(`'[^'\n]*://[^\n]*'\S*|\S+://\S+`)
	cutURL  = regexp.MustCompile(`://[^\n]*$`)
)

// URL returns one argument or word with everything from "://" to the last @
// replaced. A token can stand in either half of the user part, and a password
// can hold any character. So https://a:1/b@host has two readings, and this
// hides a server name before an @ in a path rather than show a password.
func URL(text string) string {
	return userInfo.ReplaceAllString(text, "://xxxxx@")
}

// Text applies URL to every word or quoted part of text that holds a URL.
func Text(text string) string {
	return urlWord.ReplaceAllStringFunc(text, URL)
}

// CutText is Text for output that a size limit has cut off. It hides all of a URL
// in the last line, which can have lost the @ after its password.
func CutText(text string) string {
	return Text(cutURL.ReplaceAllString(text, "://xxxxx"))
}
