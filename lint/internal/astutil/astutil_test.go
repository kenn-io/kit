package astutil

import (
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestImports(t *testing.T) {
	for spec, want := range map[string]bool{
		`"testing/synctest"`:        true,
		"`testing/synctest`":        true,
		`st "testing/synctest"`:     true,
		`"testing/\x73ynctest"`:     true,
		`"testing"`:                 false,
		`"example.com/synctest"`:    false,
		`synctest "testing/iotest"`: false,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "a.go", "package a\nimport "+spec, parser.ImportsOnly)
		require.NoError(t, err)
		assert.Equal(t, want, Imports(file, "testing/synctest"), spec)
	}
}
