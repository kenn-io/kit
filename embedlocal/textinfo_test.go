package embedlocal

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
)

func TestTextInfoFor(t *testing.T) {
	nomic := TextInfo{Name: TextModel, Title: "Nomic Embed Text v1.5", Languages: "English", Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: ", DownloadBytes: 274290560, IndexTimes: []IndexTime{{HardwareCPU, 1350 * time.Minute}, {HardwareT600, 384 * time.Minute}, {HardwareA4000, 534 * time.Second}, {HardwareM4, 1068 * time.Second}}}
	for _, tc := range []struct {
		name string
		want TextInfo
	}{
		{"", nomic},
		{"nomic-embed-text", nomic},
		{"nomic-embed-text:latest", nomic},
		{"nomic-embed-text:v1.5", nomic},
		{embedassets.DefaultTextHFRef, nomic},
		{Granite30MModel, TextInfo{Name: Granite30MModel, Title: "Granite 30M", Languages: "English", Dimensions: 384, MaxTokens: 512, DownloadBytes: 62523136, IndexTimes: []IndexTime{{HardwareCPU, 144 * time.Minute}, {HardwareT600, 2442 * time.Second}, {HardwareA4000, 552 * time.Second}, {HardwareM4, 234 * time.Second}}}},
		{EmbeddingGemma300MModel, TextInfo{Name: EmbeddingGemma300MModel, Title: "EmbeddingGemma 300M", Languages: "100+ languages", Dimensions: 768, MaxTokens: 2048, QueryPrefix: "task: search result | query: ", DocumentPrefix: "title: none | text: ", DownloadBytes: 333590944, IndexTimes: []IndexTime{{HardwareCPU, 654 * time.Minute}, {HardwareT600, 216 * time.Minute}, {HardwareA4000, 510 * time.Second}, {HardwareM4, 870 * time.Second}}}},
		{Nemotron35Embed1BModel, TextInfo{Name: Nemotron35Embed1BModel, Title: "Nemotron 3.5 Embed 1B", Languages: "26+ languages", Dimensions: 2048, MaxTokens: 32768, QueryPrefix: "query: ", DocumentPrefix: "passage: ", DownloadBytes: 749355104, IndexTimes: []IndexTime{{HardwareCPU, 3606 * time.Minute}, {HardwareT600, 606 * time.Minute}, {HardwareA4000, 1434 * time.Second}, {HardwareM4, 102 * time.Minute}}}},
		{Nemotron35Embed8BModel, TextInfo{Name: Nemotron35Embed8BModel, Title: "Nemotron 3.5 Embed 8B", Languages: "26+ languages", Dimensions: 4096, MaxTokens: 32768, QueryPrefix: "query: ", DocumentPrefix: "passage: ", DownloadBytes: 4896392704, IndexTimes: []IndexTime{{HardwareCPU, 28116 * time.Minute}, {HardwareA4000, 66 * time.Minute}, {HardwareM4, 846 * time.Minute}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info, ok := TextInfoFor(" " + tc.name + " ")
			require.True(t, ok)
			assert.Equal(t, tc.want, info)
			info.IndexTimes[0].Duration = 0
			again, ok := TextInfoFor(tc.name)
			require.True(t, ok)
			assert.Equal(t, tc.want, again)
		})
	}
	_, ok := TextInfoFor("unknown/model")
	assert.False(t, ok)
}

func TestTextModels(t *testing.T) {
	models := TextModels()
	require.Len(t, models, 4)
	assert.Equal(t, []string{Granite30MModel, EmbeddingGemma300MModel, Nemotron35Embed1BModel, Nemotron35Embed8BModel}, []string{models[0].Name, models[1].Name, models[2].Name, models[3].Name})
	var names []string
	for _, model := range models {
		names = append(names, model.Name)
		assert.True(t, embedassets.ValidTextModelName(model.Name))
		assert.Positive(t, model.DownloadBytes)
		assert.Positive(t, model.Dimensions)
		assert.Positive(t, model.MaxTokens)
		assert.Contains(t, model.IndexTimes, IndexTime{HardwareCPU, model.IndexTimes[0].Duration})
		assert.Positive(t, model.IndexTimes[0].Duration)
	}
	assert.Contains(t, names, CPUDefaultModel)
	assert.Contains(t, names, GPUDefaultModel)
	assert.NotContains(t, names, TextModel)
	assert.Contains(t, models[1].IndexTimes, IndexTime{HardwareT600, 216 * time.Minute})
	models[0].Name = "changed"
	models[0].IndexTimes[0].Duration = 0
	again := TextModels()
	assert.Equal(t, Granite30MModel, again[0].Name)
	assert.Positive(t, again[0].IndexTimes[0].Duration)
}
