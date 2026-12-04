package compatmarker

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/tools/go/analysis/analysistest"
)

func TestAnalyzer(t *testing.T) {
	a := New()
	require.NoError(t, a.Flags.Set("current-version", "v1.10.0"))
	analysistest.Run(t, analysistest.TestData(), a, "a")
}
