// Package combined holds names whose fixes would interact. One run fixes the
// import; the helper has to wait for the next run.
package combined

import (
	"testing"

	ta "github.com/stretchr/testify/assert" // want "testify import must be named assert"
)

func TestHelperWaitsForImport(t *testing.T) {
	var a = ta.New(t) // want "testify assertion object must be named assert"
	a.True(true)
	ta.Equal(t, 2, 1)
}
