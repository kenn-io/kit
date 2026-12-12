package embedassets

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestModelCatalogContracts(t *testing.T) {
	catalog := Catalog()
	require.Len(t, catalog, 2)
	arctic, ok := LookupModel(ArcticXSModel)
	require.True(t, ok)
	assert.Equal(t, ModelKindText, arctic.Kind)
	require.Len(t, arctic.Assets, 1)
	assert.Equal(t, int64(45949216), arctic.Assets[0].Size)

	// Nomic is resolved through Ollama-style aliases, which
	// map to the default Hugging Face GGUF reference.
	for _, alias := range []string{"", "nomic-embed-text", "nomic-embed-text:latest", "nomic-embed-text:v1.5"} {
		_, ok := LookupModel(alias)
		assert.False(t, ok, alias)
		assert.True(t, IsDefaultTextAlias(alias), alias)
		ref, isDefault := ResolveTextModelRef(alias)
		assert.True(t, isDefault, alias)
		assert.Equal(t, DefaultTextHFRef, ref, alias)
	}
	assert.Equal(t, []string{"nomic-embed-text", "nomic-embed-text:latest", "nomic-embed-text:v1.5"}, TextAliases())

	// Pin AuraFace-v1 model, revision, recipe, and detector/recognizer specs.
	face, ok := LookupModel(FaceModel)
	require.True(t, ok)
	assert.Equal(t, FaceModel, face.Name)
	assert.Equal(t, ModelKindFace, face.Kind)
	assert.Equal(t, FaceRevision, face.Revision)
	assert.Equal(t, FaceRecipe, face.Recipe)
	assert.True(t, IsFaceModel(FaceModel))
	require.NotNil(t, face.Face)
	assert.Equal(t, "yunet.onnx", face.Face.Detector.File)
	assert.False(t, face.Face.Detector.DynamicBatch)
	assert.Equal(t, "glintr100.onnx", face.Face.Recognizer.File)
	assert.True(t, face.Face.Recognizer.DynamicBatch)
	assert.Equal(t, 512, face.Face.Recognizer.Dimensions)

	_, ok = LookupModel("unknown-model")
	assert.False(t, ok)
}

func TestTextModelRefClassification(t *testing.T) {
	// A host absolute path: Windows refuses a rooted path without a drive.
	absGGUF := filepath.Join(t.TempDir(), "embed.gguf")
	for _, tc := range []struct {
		name      string
		input     string
		wantValid bool
		wantLocal bool
		wantHF    bool
		wantRef   string
		wantDef   bool
	}{
		{name: "default alias", input: "nomic-embed-text", wantValid: true, wantRef: DefaultTextHFRef, wantDef: true},
		{name: "latest alias", input: "nomic-embed-text:latest", wantValid: true, wantRef: DefaultTextHFRef, wantDef: true},
		{name: "v1.5 alias", input: "nomic-embed-text:v1.5", wantValid: true, wantRef: DefaultTextHFRef, wantDef: true},
		{name: "hf repo without tag", input: "Qwen/Qwen3-Embedding-0.6B-GGUF", wantValid: true, wantHF: true, wantRef: "Qwen/Qwen3-Embedding-0.6B-GGUF"},
		{name: "hf repo with quant tag", input: "Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0", wantValid: true, wantHF: true, wantRef: "Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0"},
		{name: "local absolute path", input: absGGUF, wantValid: true, wantLocal: true, wantRef: absGGUF},
		{name: "local relative path", input: "./embed.GGUF", wantValid: true, wantLocal: true, wantRef: "./embed.GGUF"},
		{name: "face model rejected as text", input: FaceModel, wantValid: false, wantRef: FaceModel},
		{name: "bare unknown name", input: "other", wantValid: false, wantRef: "other"},
		{name: "empty name", input: "", wantValid: false, wantRef: DefaultTextHFRef, wantDef: true},
		{name: "hf empty tag", input: "org/model:", wantValid: false, wantRef: "org/model:"},
		{name: "hf double slash", input: "org/sub/model", wantValid: false, wantRef: "org/sub/model"},
		{name: "hf leading dash", input: "-org/model", wantValid: false, wantRef: "-org/model"},
		{name: "bare .gguf extension", input: ".gguf", wantValid: false, wantRef: ".gguf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.wantValid, ValidTextModelName(tc.input))
			assert.Equal(t, tc.wantLocal, IsLocalGGUFPath(tc.input))
			assert.Equal(t, tc.wantHF, IsValidHFRef(tc.input))
			ref, isDef := ResolveTextModelRef(tc.input)
			assert.Equal(t, tc.wantRef, ref)
			assert.Equal(t, tc.wantDef, isDef)
		})
	}
}

func TestCanonicalTextModelSpellsOutOllamaNames(t *testing.T) {
	const full = "ollama:registry.ollama.ai/library/nomic-embed-text:latest"
	for _, name := range []string{"ollama:nomic-embed-text", "ollama:library/nomic-embed-text:latest", full} {
		got, err := CanonicalTextModel(name)
		require.NoError(t, err)
		assert.Equal(t, full, got, name)
	}
	other, err := CanonicalTextModel("ollama:nomic-embed-text:v1.5")
	require.NoError(t, err)
	assert.NotEqual(t, full, other)
}
