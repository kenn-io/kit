package embedlocal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
)

var _ = map[TextInfo]struct{}{}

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
			assert.Equal(t, info.DownloadBytes, prefetchDownloadBytes(model.Name))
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

func TestTextInfoForNomicAliases(t *testing.T) {
	nomic, ok := TextInfoFor(TextModel)
	require.True(t, ok)
	assert.Equal(t, nomic.DownloadBytes, prefetchDownloadBytes(TextModel))
	for _, name := range []string{"", "nomic-embed-text", "nomic-embed-text:latest", "nomic-embed-text:v1.5", embedassets.DefaultTextHFRef} {
		info, ok := TextInfoFor(" " + name + " ")
		require.True(t, ok, name)
		assert.Equal(t, nomic, info)
	}
	_, ok = TextInfoFor("unknown/model")
	assert.False(t, ok)
}
