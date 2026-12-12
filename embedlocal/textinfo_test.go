package embedlocal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/kit/internal/embedassets"
)

func TestTextInfoFor(t *testing.T) {
	for _, tc := range []struct {
		input, name string
		found       bool
	}{
		{"", TextModel, true},
		{"  " + embedassets.DefaultTextHFRef + "  ", TextModel, true},
		{ArcticXSModel, ArcticXSModel, true},
		{FaceModel, "", false},
	} {
		t.Run(tc.input, func(t *testing.T) {
			info, ok := TextInfoFor(tc.input)
			assert.Equal(t, tc.found, ok)
			assert.Equal(t, tc.name, info.Name)
		})
	}
}
