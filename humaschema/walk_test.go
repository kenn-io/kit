package humaschema_test

import (
	"encoding/json"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/humaschema"
)

func TestWalk(t *testing.T) {
	const prefix = "#/components/schemas/"
	reg := huma.NewMapRegistry(prefix, huma.DefaultSchemaNamer)
	root := &huma.Schema{Properties: map[string]*huma.Schema{
		"first":   {Ref: prefix + "Child"},
		"second":  {Ref: prefix + "Child"},
		"missing": {Ref: prefix + "Missing"},
	}}
	additional := &huma.Schema{}
	nested := &huma.Schema{
		Items: &huma.Schema{}, Not: &huma.Schema{},
		AdditionalProperties: additional,
		OneOf:                []*huma.Schema{nil, {}},
		AnyOf:                []*huma.Schema{{}},
		AllOf:                []*huma.Schema{{}},
	}
	child := &huma.Schema{
		AdditionalProperties: false,
		Properties: map[string]*huma.Schema{
			"parent": {Ref: prefix + "Root"},
			"nested": nested,
		},
	}
	reg.Map()["Root"] = root
	reg.Map()["Child"] = child
	before, err := json.Marshal(reg)
	require.NoError(t, err)

	want := []*huma.Schema{
		root, child, nested, nested.Items, nested.Not,
		additional, nested.OneOf[1], nested.AnyOf[0], nested.AllOf[0],
	}
	for range 2 {
		counts := map[*huma.Schema]int{}
		humaschema.Walk(reg, []*huma.Schema{nil, root, root}, func(s *huma.Schema) {
			counts[s]++
		})
		assert.Len(t, counts, len(want))
		for _, s := range want {
			assert.Equal(t, 1, counts[s])
		}
	}
	after, err := json.Marshal(reg)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestWalkReferenceCycle(t *testing.T) {
	const prefix = "#/components/schemas/"
	reg := huma.NewMapRegistry(prefix, huma.DefaultSchemaNamer)
	reg.Map()["A"] = &huma.Schema{Ref: prefix + "B"}
	reg.Map()["B"] = &huma.Schema{Ref: prefix + "A"}
	var visits int
	humaschema.Walk(reg, []*huma.Schema{reg.Map()["A"]}, func(*huma.Schema) {
		visits++
	})
	assert.Zero(t, visits)
}

func TestWalkSharedChild(t *testing.T) {
	reg := huma.NewMapRegistry("#/components/schemas/", huma.DefaultSchemaNamer)
	child := &huma.Schema{}
	reg.Map()["Child"] = child
	first := &huma.Schema{Items: child, Properties: map[string]*huma.Schema{"empty": nil}}
	second := &huma.Schema{Not: &huma.Schema{Ref: "#/components/schemas/Child"}}
	counts := map[*huma.Schema]int{}
	humaschema.Walk(reg, []*huma.Schema{first, second}, func(s *huma.Schema) {
		counts[s]++
	})
	assert.Len(t, counts, 3)
	assert.Equal(t, 1, counts[first])
	assert.Equal(t, 1, counts[second])
	assert.Equal(t, 1, counts[child])
}
