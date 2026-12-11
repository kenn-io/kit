package embedassets

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelCatalogContracts(t *testing.T) {
	catalog := Catalog()
	require.Len(t, catalog, 3)

	// Pin nomic-embed-text aliases, dimensions, MRL, tokenizer, and pooling.
	for _, alias := range []string{"nomic-embed-text", "nomic-embed-text:latest", "nomic-embed-text:v1.5"} {
		spec, ok := LookupModel(alias)
		require.True(t, ok, alias)
		assert.Equal(t, TextModel, spec.Name)
		assert.Equal(t, ModelKindText, spec.Kind)
		assert.Equal(t, TextModel, spec.OllamaName)
		require.NotNil(t, spec.Text)
		assert.Equal(t, 768, spec.Text.Dimensions)
		assert.Equal(t, 2048, spec.Text.MaxTokens)
		assert.Equal(t, TokenizerWordPiece, spec.Text.Tokenizer)
		assert.Equal(t, PoolingMean, spec.Text.Pooling)
		assert.True(t, spec.Text.ValidDimensions(0))
		assert.True(t, spec.Text.ValidDimensions(1))
		assert.True(t, spec.Text.ValidDimensions(256))
		assert.True(t, spec.Text.ValidDimensions(768))
		assert.False(t, spec.Text.ValidDimensions(-1))
		assert.False(t, spec.Text.ValidDimensions(769))
	}
	assert.Equal(t, []string{"nomic-embed-text", "nomic-embed-text:latest", "nomic-embed-text:v1.5", ArcticXSModel, "snowflake-arctic-embed:xs"}, TextAliases())
	for _, name := range []string{ArcticXSModel, "snowflake-arctic-embed:xs"} {
		spec, ok := LookupModel(name)
		require.True(t, ok)
		assert.Equal(t, ArcticXSModel, spec.Name)
		assert.Equal(t, []string{"cpu"}, spec.Engines)
		require.NotNil(t, spec.Text)
		assert.Equal(t, 384, spec.Text.Dimensions)
		assert.Equal(t, 512, spec.Text.MaxTokens)
		assert.Equal(t, PoolingCLS, spec.Text.Pooling)
		assert.True(t, spec.Text.ValidDimensions(384))
		assert.False(t, spec.Text.ValidDimensions(768))
		require.Len(t, spec.Assets, 2)
		assert.Equal(t, int64(45297886), spec.Assets[0].Size)
		assert.Equal(t, "7ada3139e0a5af010c5e810cbb1dcda277d30fe969fe98231943b84fb0704172", spec.Assets[0].Digest)
		assert.Equal(t, int64(711649), spec.Assets[1].Size)
		assert.Equal(t, "91f1def9b9391fdabe028cd3f3fcc4efd34e5d1f08c3bf2de513ebb5911a1854", spec.Assets[1].Digest)
	}

	// Pin AuraFace-v1 model, revision, recipe, and detector/recognizer specs.
	face, ok := LookupModel(FaceModel)
	require.True(t, ok)
	assert.Equal(t, FaceModel, face.Name)
	assert.Equal(t, ModelKindFace, face.Kind)
	assert.Equal(t, FaceRevision, face.Revision)
	assert.Equal(t, FaceRecipe, face.Recipe)
	assert.Empty(t, face.OllamaName)
	require.NotNil(t, face.Face)
	assert.Equal(t, "yunet.onnx", face.Face.Detector.File)
	assert.False(t, face.Face.Detector.DynamicBatch)
	assert.Equal(t, "glintr100.onnx", face.Face.Recognizer.File)
	assert.True(t, face.Face.Recognizer.DynamicBatch)
	assert.Equal(t, 512, face.Face.Recognizer.Dimensions)

	_, ok = LookupModel("unknown-model")
	assert.False(t, ok)
}

func TestTextSpecDiscreteAndExactDimensions(t *testing.T) {
	exact := TextSpec{Dimensions: 1024}
	assert.True(t, exact.ValidDimensions(0))
	assert.True(t, exact.ValidDimensions(1024))
	assert.False(t, exact.ValidDimensions(512))

	discrete := TextSpec{Dimensions: 768, MRL: []int{128, 256, 512, 768}}
	assert.True(t, discrete.ValidDimensions(128))
	assert.True(t, discrete.ValidDimensions(512))
	assert.False(t, discrete.ValidDimensions(300))
}
