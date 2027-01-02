package yamlio_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"go.kenn.io/kit/internal/yamlio"
)

func TestEncodePreservesEmojiAcrossStyles(t *testing.T) {
	t.Parallel()

	const input = `title: Launch 🚀
hype: "ship it 🔥 🚀"
single: 'celebrate 🎉'
literal: |
  first line 🔥
  second line 🚀
flow: [🔥, 🚀]
literal_escape: '\U0001F525'
prefix_collision: "kym0z kym0x0z 🔥"
`
	var doc yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(input), &doc))

	encoded, err := yamlio.Encode(&doc, 2)
	require.NoError(t, err)
	text := string(encoded)

	assert.NotContains(t, text, `\U0001F525`+"\n")
	assert.NotContains(t, text, `\U0001F680`)
	assert.Contains(t, text, "title: Launch 🚀\n")
	assert.Contains(t, text, `hype: "ship it 🔥 🚀"`+"\n")
	assert.Contains(t, text, "single: 'celebrate 🎉'\n")
	assert.Contains(t, text, "literal: |\n  first line 🔥\n  second line 🚀\n")
	assert.Contains(t, text, "flow: [🔥, 🚀]\n")
	assert.Contains(t, text, `literal_escape: '\U0001F525'`+"\n")
	assert.Contains(t, text, `prefix_collision: "kym0z kym0x0z 🔥"`+"\n")

	var decoded map[string]any
	require.NoError(t, yaml.Unmarshal(encoded, &decoded))
	assert.Equal(t, "Launch 🚀", decoded["title"])
	assert.Equal(t, "ship it 🔥 🚀", decoded["hype"])
	assert.Equal(t, "celebrate 🎉", decoded["single"])
	assert.Equal(t, "first line 🔥\nsecond line 🚀\n", decoded["literal"])
	assert.Equal(t, []any{"🔥", "🚀"}, decoded["flow"])
	assert.Equal(t, `\U0001F525`, decoded["literal_escape"])
	assert.Equal(t, "kym0z kym0x0z 🔥", decoded["prefix_collision"])

	// Input node tree must not be mutated.
	assert.Equal(t, "Launch 🚀", doc.Content[0].Content[1].Value)
}

func TestEncodePreservesFlowEmptyNullsAndTimes(t *testing.T) {
	t.Parallel()

	const input = `flags: {draft}
partial: {a: , b: 1}
block_null:
  draft:
q: [1:30, off]
times: [2026-01-02T03:04:05Z, 2026-01-02 03:04:05]
time_map: {at: 2026-01-02T03:04:05+02:00, dur: 1:30}
quoted_time: ["1:30", '2026-01-02T03:04:05Z']
unsafe_colon: ["a: b", "a:", ":leading"]
`
	var doc yaml.Node
	require.NoError(t, yaml.Unmarshal([]byte(input), &doc))

	encoded, err := yamlio.Encode(&doc, 2)
	require.NoError(t, err)
	text := string(encoded)

	assert.Contains(t, text, "flags: {draft: null}\n")
	assert.Contains(t, text, "partial: {a: null, b: 1}\n")
	assert.Contains(t, text, "q: [1:30, off]\n")
	assert.Contains(t, text, "times: [2026-01-02T03:04:05Z, 2026-01-02 03:04:05]\n")
	assert.Contains(t, text, "time_map: {at: 2026-01-02T03:04:05+02:00, dur: 1:30}\n")
	assert.Contains(t, text, `quoted_time: ["1:30", '2026-01-02T03:04:05Z']`+"\n")

	var decoded map[string]any
	require.NoError(t, yaml.Unmarshal(encoded, &decoded))

	flags, ok := decoded["flags"].(map[string]any)
	require.True(t, ok)
	val, exists := flags["draft"]
	assert.True(t, exists)
	assert.Nil(t, val)

	partial, ok := decoded["partial"].(map[string]any)
	require.True(t, ok)
	assert.Nil(t, partial["a"])
	assert.Equal(t, 1, partial["b"])

	times, ok := decoded["times"].([]any)
	require.True(t, ok)
	require.Len(t, times, 2)
	assert.Equal(t, time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC), times[0])
	assert.Equal(t, time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC), times[1])

	timeMap, ok := decoded["time_map"].(map[string]any)
	require.True(t, ok)
	_, isTime := timeMap["at"].(time.Time)
	assert.True(t, isTime)
	assert.Equal(t, "1:30", timeMap["dur"])

	// Re-encoding the encoded result must be stable.
	var secondDoc yaml.Node
	require.NoError(t, yaml.Unmarshal(encoded, &secondDoc))
	secondEncoded, err := yamlio.Encode(&secondDoc, 2)
	require.NoError(t, err)
	assert.Equal(t, text, string(secondEncoded))
}

func TestEncodeQuotesUnstyledStringTimestampInFlowMapping(t *testing.T) {
	t.Parallel()

	// Programmatically built !!str nodes holding RFC3339 timestamps inside flow
	// mappings must stay !!str (quoted), not turn into !!timestamp.
	root := &yaml.Node{
		Kind: yaml.MappingNode,
		Tag:  "!!map",
		Content: []*yaml.Node{
			{Kind: yaml.ScalarNode, Tag: "!!str", Value: "generated"},
			{
				Kind:  yaml.MappingNode,
				Tag:   "!!map",
				Style: yaml.FlowStyle,
				Content: []*yaml.Node{
					{Kind: yaml.ScalarNode, Tag: "!!str", Value: "by"},
					{Kind: yaml.ScalarNode, Tag: "!!str", Value: "editor"},
					{Kind: yaml.ScalarNode, Tag: "!!str", Value: "at"},
					{Kind: yaml.ScalarNode, Tag: "!!str", Value: "2026-12-30T04:50:07Z"},
				},
			},
		},
	}

	encoded, err := yamlio.Encode(root, 2)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `at: "2026-12-30T04:50:07Z"`)
}
