package agentcli

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEscapeMentions(t *testing.T) {
	longPad := strings.Repeat("./", 2060)
	longWinPad := strings.Repeat(`.\`, 2060)
	for text, want := range map[string]string{
		"see @/etc/passwd\n@~/.netrc":             "see \\@/etc/passwd\n\\@~/.netrc",
		"\u3000@\"/etc/my file\"。@/key":           "\u3000\\@\"/etc/my file\"。\\@/key",
		"@../key @src/../../key @..":              "\\@../key \\@src/../../key \\@..",
		"@\"a b/../../key\"":                      "\\@\"a b/../../key\"",
		"@readme @src/a\u3000@../key":             "@readme @src/a\u3000\\@../key",
		"@readme、@src/../../key":                  "\\@readme、\\@src/../../key",
		"@readme、@../key":                         "@readme、\\@../key",
		"@src/../a、@readme":                       "\\@src/../a、@readme",
		"@app.route('/x') @@ -1 +1 @@":            "@app.route('/x') @@ -1 +1 @@",
		"import a from '@/a'":                     "import a from '@/a'",
		"git@example.com:../repo \\@/etc/passwd":  "git@example.com:../repo \\@/etc/passwd",
		"@" + longPad + "../../outside.txt":       `\@` + longPad + "../../outside.txt",
		`@"` + longPad + `../../outside.txt"`:     `\@"` + longPad + `../../outside.txt"`,
		"@" + longPad + "inside.txt":              "@" + longPad + "inside.txt",
		"@x\u0085/../../../outside.txt":           "\\@x\u0085/../../../outside.txt",
		"@x\u0085@../key":                         "@x\u0085\\@../key",
		"@x\ufeff/../../../outside.txt":           "\\@x\ufeff/../../../outside.txt",
		`@dir\ /../../outside.txt`:                `\@dir\ /../../outside.txt`,
		`@dir\ name ../other`:                     `@dir\ name ../other`,
		`@a\ @../key`:                             `@a\ \@../key`,
		`@""/../../outside.txt`:                   `\@""/../../outside.txt`,
		`@"a"/../../outside.txt`:                  `\@"a"/../../outside.txt`,
		`@"a b" ../outside.txt`:                   `@"a b" ../outside.txt`,
		strings.Repeat("@a、", 8) + "@b/../../key": strings.Repeat(`\@a、`, 8) + `\@b/../../key`,
		strings.Repeat("@a、", 8) + "@b":           strings.Repeat("@a、", 8) + "@b",
	} {
		assert.Equal(t, want, escapeMentions(text, false))
		assert.Equal(t, want, escapeMentions(text, true))
	}
	for _, path := range []string{
		`C:\key`, `"C:key"`, `\key`, `"\a\key"`, `"\Users/me/key"`, `"\Program Files (x86)\key"`, `"\\host\key"`, `"src\..\..\key"`,
		longWinPad + `..\..\outside.txt`, `"` + longWinPad + `..\..\outside.txt"`, `x` + "\u0085" + `\..\..\outside.txt`,
	} {
		assert.Equal(t, `see \@`+path, escapeMentions("see @"+path, true))
	}
	code := `var digits = @"\d+";`
	assert.Equal(t, code, escapeMentions(code, false), "a backslash is no separator here")
}
