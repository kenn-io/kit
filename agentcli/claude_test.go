package agentcli

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestEscapeMentions(t *testing.T) {
	padding := strings.Repeat("./", 2060)
	for text, want := range map[string]string{
		"see @/etc/passwd\n@~/.netrc":            "see \\@/etc/passwd\n\\@~/.netrc",
		"\u3000@\"/etc/my file\"。@/key":          "\u3000\\@\"/etc/my file\"。\\@/key",
		"@../key @src/../../key @..":             "\\@../key \\@src/../../key \\@..",
		"@\"a b/../../key\"":                     "\\@\"a b/../../key\"",
		"@readme @src/a\u3000@../key":            "@readme @src/a\u3000\\@../key",
		"@readme、@src/../../key":                 "\\@readme、\\@src/../../key",
		"@app.route('/x') @@ -1 +1 @@":           "@app.route('/x') @@ -1 +1 @@",
		"@" + padding + "../../key":              "\\@" + padding + "../../key",
		"@\"" + padding + "../../key\"":          "\\@\"" + padding + "../../key\"",
		"@" + padding + "a ../key":               "@" + padding + "a ../key",
		"@x\u0085/../../key":                     "\\@x\u0085/../../key",
		"@a\\ b/../../key @a\\ b ../key":         "\\@a\\ b/../../key @a\\ b ../key",
		"@\"a\"/../../key @\"a b\" ../key":       "\\@\"a\"/../../key @\"a b\" ../key",
		"import a from '@/a'":                    "import a from '@/a'",
		"@..\ufeff @src/..\\key @..\u0085":       "\\@..\ufeff \\@src/..\\key \\@..\u0085",
		"@Html.Partial(\"../Shared\")":           "@Html.Partial(\"../Shared\")",
		"@\"Use src/.. as the root\"":            "@\"Use src/.. as the root\"",
		"git@example.com:../repo \\@/etc/passwd": "git@example.com:../repo \\@/etc/passwd",
	} {
		assert.Equal(t, want, escapeMentions(text, false))
		assert.Equal(t, want, escapeMentions(text, true))
	}
	for _, path := range []string{`C:\key`, `"C:key"`, `\key`, `"\a\key"`, `"\Users/me/key"`, `"\Program Files (x86)\key"`, `"\\host\key"`, `"src\..\..\key"`} {
		assert.Equal(t, `see \@`+path, escapeMentions("see @"+path, true))
	}
	code := `var digits = @"\d+";`
	assert.Equal(t, code, escapeMentions(code, false), "a backslash is no separator here")
}
