package packagesize

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	limits := Limits{MaxLines: 20, Ceilings: map[string]int{"allowed": 25, "outgrown": 24}}
	analysistest.Run(t, analysistest.TestData(), New(limits), "small", "large", "allowed", "outgrown", "generated", "tests")
}

func TestNegativeLimit(t *testing.T) {
	_, err := New(Limits{MaxLines: -1}).Run(&analysis.Pass{})
	require.ErrorContains(t, err, "want a positive number")
}

func TestCeilingFlag(t *testing.T) {
	a := New(Limits{})
	require.NoError(t, a.Flags.Set("max-lines", "20"))
	require.NoError(t, a.Flags.Set("ceiling", "allowed=25"))
	require.NoError(t, a.Flags.Set("ceiling", "outgrown=24"))
	analysistest.Run(t, analysistest.TestData(), a, "large", "allowed", "outgrown")

	for _, bad := range []string{"allowed", "allowed=", "allowed=many", "allowed=0", "=5"} {
		assert.ErrorContains(t, a.Flags.Set("ceiling", bad), "want path=lines", bad)
	}
}
