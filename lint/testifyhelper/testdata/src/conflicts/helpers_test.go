package conflicts

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestField(t *testing.T) {
	e := env{is: assert.New(t)}
	e.is.Equal(1, 1)
}

func TestSecondHelper(t *testing.T) {
	recorder := &testing.T{}
	mock := assert.New(recorder) // want "testify assertion object must be named assert"
	assert := assert.New(t)
	assert.True(true)
	mock.True(true)
}
