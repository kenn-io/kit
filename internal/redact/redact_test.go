package redact

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestURL(t *testing.T) {
	for text, want := range map[string]string{
		"https://alice:secret@example.com/a/b":            "https://xxxxx@example.com/a/b",
		"https://token@example.com/repo":                  "https://xxxxx@example.com/repo",
		"https://alice:123/se@cret?#@example.com/repo":    "https://xxxxx@example.com/repo",
		"https://alice:se cret\n@example.com":             "https://xxxxx@example.com",
		"https://alice:secret%://tail@example.com/repo":   "https://xxxxx@example.com/repo",
		"remote.origin.url=https://a:secret@example.com/": "remote.origin.url=https://xxxxx@example.com/",
		"https://example.com/@scope/repo":                 "https://xxxxx@scope/repo",
		"https://example.com/repo":                        "https://example.com/repo",
		"git@example.com:org/repo.git":                    "git@example.com:org/repo.git",
	} {
		assert.Equal(t, want, URL(text), text)
	}
}

func TestText(t *testing.T) {
	assert.Equal(t, "fatal: unable to access 'https://xxxxx@example.com/repo/': URL rejected, see me@example.com",
		Text("fatal: unable to access 'https://alice:se/cret@example.com/repo/': URL rejected, see me@example.com"))
	assert.Equal(t, "fatal: unable to access 'https://xxxxx@example.com/repo/': URL rejected, see me@example.com",
		Text("fatal: unable to access 'https://alice:se cret@example.com/repo/': URL rejected, see me@example.com"))
	assert.Equal(t, "fatal: unable to access 'https://xxxxx@example.com/repo/': Could not resolve host 'example.com'",
		Text("fatal: unable to access 'https://alice:se'cret@example.com/repo/': Could not resolve host 'example.com'"))
	assert.Equal(t, "fatal: unable to access 'https://xxxxx@example.com/repo/': URL rejected",
		Text("fatal: unable to access 'https://alice:se' cr/et@example.com/repo/': URL rejected"))
	assert.Equal(t, "warning: 'https://xxxxx@two.example/repo",
		Text("warning: 'https://one.example/repo' redirected to https://alice:se'cret@two.example/repo"))
	assert.Equal(t, "fatal: https://xxxxx@one.example/a\nhint: ssh://xxxxx@two.example:22/ me@example.com",
		Text("fatal: https://a:secret@one.example/a\nhint: ssh://token@two.example:22/ me@example.com"))
}

func TestCutText(t *testing.T) {
	assert.Equal(t, "hint: see https://example.com/help\nfatal: unable to access 'https://xxxxx",
		CutText("hint: see https://example.com/help\nfatal: unable to access 'https://alice:se cr://et"))
	assert.Equal(t, "warning: https://xxxxx@example.com/repo\nfatal: unable to access 'https://xxxxx",
		CutText("warning: https://token@example.com/repo\nfatal: unable to access 'https://alice:se cr@et"))
}
