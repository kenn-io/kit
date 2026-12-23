// Package conflicts holds names that a rename would break. The analyzer
// reports them without a fix, so there are no golden files.
package conflicts

import (
	"testing"

	tassert "github.com/stretchr/testify/assert" // want "testify import must be named assert"
	req "github.com/stretchr/testify/require"    // want "testify import must be named require"
)

type env struct {
	is *tassert.Assertions // want "testify assertion object must be named assert"
}

func TestShadowedImport(t *testing.T) {
	assert := tassert.New(t)
	assert.True(true)
	tassert.Equal(t, 2, 1)
	require := []int{1}
	req.NotNil(t, require)
}
