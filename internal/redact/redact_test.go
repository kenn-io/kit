package redact

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestURL(t *testing.T) {
	for text, want := range map[string]string{
		"https://alice:secret@example.com/a@b":              "https://xxxxx@example.com/a@b",
		"https://token@example.com/repo":                    "https://xxxxx@example.com/repo",
		"https://alice:se/cret@example.com/repo":            "https://xxxxx@example.com/repo",
		"https://alice:se cret\n@example.com":               "https://xxxxx@example.com",
		"remote.origin.url=https://a:secret@example.com/":   "remote.origin.url=https://xxxxx@example.com/",
		"remote.origin.url=https://example.com/@scope/repo": "remote.origin.url=https://example.com/@scope/repo",
		"https://example.com/@scope/repo":                   "https://example.com/@scope/repo",
		"git@example.com:org/repo.git":                      "git@example.com:org/repo.git",
	} {
		assert.Equal(t, want, URL(text), text)
	}
}
