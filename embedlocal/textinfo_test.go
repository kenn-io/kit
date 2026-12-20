package embedlocal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal/embedassets"
)

func TestTextModels(t *testing.T) {
	models := TextModels()
	require.NotEmpty(t, models)
	var names []string
	for _, model := range models {
		t.Run(model.Name, func(t *testing.T) {
			assert.True(t, embedassets.ValidTextModelName(model.Name))
			assert.NotEmpty(t, model.Title)
			assert.NotEmpty(t, model.Languages)
			assert.Positive(t, model.DownloadBytes)
			assert.Positive(t, model.Dimensions)
			assert.Positive(t, model.MaxTokens)
			var hasCPU bool
			for _, timing := range model.IndexTimes {
				if timing.Hardware == HardwareCPU {
					hasCPU = true
					assert.Positive(t, timing.Duration)
				}
			}
			assert.True(t, hasCPU)
			info, ok := TextInfoFor(model.Name)
			require.True(t, ok)
			assert.Equal(t, model.TextInfo, info)
		})
		names = append(names, model.Name)
	}
	assert.Contains(t, names, CPUDefaultModel)
	assert.Contains(t, names, GPUDefaultModel)
	assert.NotContains(t, names, TextModel)

	original := TextModels()
	for i := range models {
		require.NotEmpty(t, models[i].IndexTimes)
		models[i].Name = "changed"
		models[i].IndexTimes[0].Duration = 0
	}
	assert.Equal(t, original, TextModels())
}

func TestTextInfoFor(t *testing.T) {
	nomic := TextInfo{Name: TextModel, Title: "Nomic Embed Text v1.5", Languages: "English", Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: ", DownloadBytes: 274_290_560}
	for _, tc := range []struct {
		name string
		want TextInfo
		ok   bool
	}{
		{TextModel, nomic, true},
		{Granite30MModel, TextInfo{Name: Granite30MModel, Title: "Granite 30M", Languages: "English", Dimensions: 384, MaxTokens: 512, DownloadBytes: 62_523_136}, true},
		{EmbeddingGemma300MModel, TextInfo{Name: EmbeddingGemma300MModel, Title: "EmbeddingGemma 300M", Languages: "100+ languages", Dimensions: 768, MaxTokens: 2048, QueryPrefix: "task: search result | query: ", DocumentPrefix: "title: none | text: ", DownloadBytes: 333_590_944}, true},
		{Nemotron35Embed1BModel, TextInfo{Name: Nemotron35Embed1BModel, Title: "Nemotron 3.5 Embed 1B", Languages: "26+ languages", Dimensions: 2048, MaxTokens: 32768, QueryPrefix: "query: ", DocumentPrefix: "passage: ", DownloadBytes: 749_355_104}, true},
		{Nemotron35Embed8BModel, TextInfo{Name: Nemotron35Embed8BModel, Title: "Nemotron 3.5 Embed 8B", Languages: "26+ languages", Dimensions: 4096, MaxTokens: 32768, QueryPrefix: "query: ", DocumentPrefix: "passage: ", DownloadBytes: 4_896_392_704}, true},
		{"", nomic, true},
		{"nomic-embed-text", nomic, true},
		{"nomic-embed-text:latest", nomic, true},
		{"nomic-embed-text:v1.5", nomic, true},
		{embedassets.DefaultTextHFRef, nomic, true},
		{"  ", nomic, true},
		{" nomic-embed-text ", nomic, true},
		{"  nomic-embed-text:latest  ", nomic, true},
		{" nomic-embed-text:v1.5 ", nomic, true},
		{" " + embedassets.DefaultTextHFRef + " ", nomic, true},
		{"unknown/model", TextInfo{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := TextInfoFor(tc.name)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.want, got)
		})
	}
}
