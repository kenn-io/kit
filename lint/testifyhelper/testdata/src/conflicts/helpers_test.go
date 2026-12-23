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

func TestPackageStillUsed(t *testing.T) {
	a, r := assert.New(t), 1 // want "testify assertion object must be named assert"
	a.True(r == 1)
	assert.Equal(t, 2, 1)
}

func ignore(_ *assert.Assertions) {}

func TestReassignedArgument(t *testing.T) {
	target := &testing.T{}
	a := assert.New(target) // want "testify assertion object must be named assert"
	target = t
	a.True(false)
	assert.True(target, true)
}

func TestReassignedByRange(t *testing.T) {
	a := assert.New(t) // want "testify assertion object must be named assert"
	for _, t = range []*testing.T{{}} {
		a.True(false)
		assert.True(t, true)
	}
}

func TestReassignedParameter(t *testing.T) {
	real := t
	(t) = &testing.T{}
	assert.True(t, true)
	(t) = real
	assert.True(t, true)
	assert.True(t, true)
	assert.True(t, false) // want "test has 4 direct testify package calls"
}

func TestShadowedByRange(t *testing.T) {
	for _, t := range []*testing.T{t, {}} {
		assert.True(t, true)
		assert.True(t, true)
		assert.True(t, true)
		assert.True(t, true) // want "test has 4 direct testify package calls"
	}
}
