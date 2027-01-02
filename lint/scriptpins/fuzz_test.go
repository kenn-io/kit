package scriptpins

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// FuzzScan checks that malformed files neither panic nor produce positions
// outside the file.
func FuzzScan(f *testing.F) {
	names := []string{"a.sh", "Makefile", "a.ps1", "Dockerfile", ".github/ci.yml", "package.json", "mise.toml"}
	for _, src := range []string{
		"X=\"${Y:-npx}\" bash -c 'npx tool' <<EOF\n$(npx tool)\nEOF",
		"X := $(call f,npx a)$(shell npx tool)\n\t@$$(npx tool) ${Y} $",
		"$x = \"npx tool\"; & 'npx' `\n tool # npx",
		"RUN [\"sh\", \"-c\", \"a\\nnpx tool\"]\nRUN a \\\n# b\n npx tool",
		"env:\n  A: npx tool\nrun: >-\n  a\n  npx tool",
		`{"scripts": {"a": "\u0061 \"x\" npx tool"}}`,
		"[tasks]\na = { run = [\"\"\"\\\n npx tool\"\"\", 'npx tool'] }",
	} {
		for i := range names {
			f.Add(byte(i), src)
		}
	}
	f.Fuzz(func(t *testing.T, name byte, src string) {
		lines := strings.Split(strings.ReplaceAll(strings.TrimPrefix(src, "\ufeff"), "\r\n", "\n"), "\n")
		for _, scan := range []func(string, []byte) ([]Finding, error){Scan, ScanRunners} {
			findings, _ := scan(names[int(name)%len(names)], []byte(src))
			for _, finding := range findings {
				if assert.LessOrEqual(t, finding.Line, len(lines)) {
					assert.LessOrEqual(t, finding.Column, len(lines[finding.Line-1])+1)
				}
			}
		}
	})
}
