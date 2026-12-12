package embedassets

import (
	"path/filepath"
	"runtime"
	"slices"
)

// ModelKind identifies whether a catalog entry embeds text or faces.
type ModelKind string

const (
	ModelKindText ModelKind = "text"
	ModelKindFace ModelKind = "face"
)

// TokenizerKind identifies the text tokenization algorithm a model requires.
type TokenizerKind string

const (
	TokenizerWordPiece TokenizerKind = "wordpiece"
	TokenizerUnigram   TokenizerKind = "unigram"
	TokenizerBPE       TokenizerKind = "bpe"
)

// PoolingKind identifies how a text model pools token states into one vector.
type PoolingKind string

const (
	PoolingMean  PoolingKind = "mean"
	PoolingCLS   PoolingKind = "cls"
	PoolingLast  PoolingKind = "last"
	PoolingGraph PoolingKind = "graph"
)

// TextSpec captures text-model parameters independent of any inference engine.
type TextSpec struct {
	Dimensions int
	// MRL lists discrete Matryoshka widths when non-empty. When MRLRange is
	// true, any width in [1, Dimensions] is valid; when both are unset, only
	// exact Dimensions is accepted.
	MRL            []int
	MRLRange       bool
	MaxTokens      int
	Tokenizer      TokenizerKind
	Pooling        PoolingKind
	QueryPrefix    string
	DocumentPrefix string
	Causal         bool
	ORTInputs      []string
	ORTOutput      string
}

// ValidDimensions reports whether dims (0 meaning default) is accepted by t.
func (t TextSpec) ValidDimensions(dims int) bool {
	if dims == 0 || dims == t.Dimensions {
		return true
	}
	if dims < 1 || dims > t.Dimensions {
		return false
	}
	if t.MRLRange {
		return true
	}
	return slices.Contains(t.MRL, dims)
}

// FaceStageSpec describes one ONNX model in a face detection/recognition pipeline.
type FaceStageSpec struct {
	File         string
	Input        string
	Shape        []int64
	Outputs      []string
	Dimensions   int
	DynamicBatch bool
}

// FaceSpec describes a paired face detector and recognizer pipeline.
type FaceSpec struct {
	Detector   FaceStageSpec
	Recognizer FaceStageSpec
}

// ModelSpec is the closed, SHA-256-pinned specification of one supported model.
type ModelSpec struct {
	Name       string
	Aliases    []string
	Kind       ModelKind
	Revision   string
	Recipe     string
	OllamaName string
	DirName    string
	Assets     []Asset
	Engines    []string
	Text       *TextSpec
	Face       *FaceSpec
}

// Dir returns the revision-specific cache directory for m under root.
func (m ModelSpec) Dir(root string) string {
	return filepath.Join(root, m.DirName, m.Revision)
}

// AssetsFor returns m's assets applicable to goos/goarch. Optional llama.cpp
// GGUF weights are included only on platforms that run llama.cpp.
func (m ModelSpec) AssetsFor(goos, goarch string) []Asset {
	out := make([]Asset, 0, len(m.Assets))
	for _, a := range m.Assets {
		if a.Engine == "llama" && !supportsGGUF(goos, goarch) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// MatchesName reports whether name matches m's canonical Name or any Alias.
func (m ModelSpec) MatchesName(name string) bool {
	return name == m.Name || slices.Contains(m.Aliases, name)
}

const (
	nomicBaseURL = "https://huggingface.co/nomic-ai/nomic-embed-text-v1.5/resolve/" + revision + "/"
)

var modelCatalog = []ModelSpec{
	{
		Name:       TextModel,
		Aliases:    []string{"nomic-embed-text:latest", "nomic-embed-text:v1.5"},
		Kind:       ModelKindText,
		Revision:   revision,
		OllamaName: TextModel,
		DirName:    "nomic-embed-text-v1.5",
		Engines:    []string{"tensorrt-rtx", "llama-cuda", "llama-metal", "llama-vulkan", "cpu"},
		Assets: []Asset{
			{
				Name:   "model.onnx",
				URL:    nomicBaseURL + "onnx/model_fp16.onnx",
				Digest: "cf5b5a86edb00f895561803cfc04729090a958340b8ca2ad76c143f565f6bb04",
				Size:   273859028,
				Engine: "ort",
			},
			{
				Name:   "tokenizer.json",
				URL:    nomicBaseURL + "tokenizer.json",
				Digest: "d241a60d5e8f04cc1b2b3e9ef7a4921b27bf526d9f6050ab90f9267a1f9e5c66",
				Size:   711396,
			},
			{
				Name:     "model.gguf",
				URL:      "https://huggingface.co/nomic-ai/nomic-embed-text-v1.5-GGUF/resolve/" + ggufRevision + "/nomic-embed-text-v1.5.f16.gguf",
				Digest:   "f7af6f66802f4df86eda10fe9bbcfc75c39562bed48ef6ace719a251cf1c2fdb",
				Size:     274290560,
				Optional: true,
				Engine:   "llama",
			},
		},
		Text: &TextSpec{
			Dimensions:     768,
			MRLRange:       true,
			MaxTokens:      2048,
			Tokenizer:      TokenizerWordPiece,
			Pooling:        PoolingMean,
			QueryPrefix:    "search_query: ",
			DocumentPrefix: "search_document: ",
			ORTInputs:      []string{"input_ids", "attention_mask", "token_type_ids"},
			ORTOutput:      "last_hidden_state",
		},
	},
	{
		Name:     ArcticXSModel,
		Aliases:  []string{"snowflake-arctic-embed:xs"},
		Kind:     ModelKindText,
		Revision: "d8c86521100d3556476a063fc2342036d45c106f",
		DirName:  ArcticXSModel,
		Engines:  []string{"cpu"},
		Assets: []Asset{
			{Name: "model.onnx", URL: "https://huggingface.co/Snowflake/snowflake-arctic-embed-xs/resolve/d8c86521100d3556476a063fc2342036d45c106f/onnx/model_fp16.onnx", Digest: "7ada3139e0a5af010c5e810cbb1dcda277d30fe969fe98231943b84fb0704172", Size: 45297886, Engine: "ort"},
			{Name: "tokenizer.json", URL: "https://huggingface.co/Snowflake/snowflake-arctic-embed-xs/resolve/d8c86521100d3556476a063fc2342036d45c106f/tokenizer.json", Digest: "91f1def9b9391fdabe028cd3f3fcc4efd34e5d1f08c3bf2de513ebb5911a1854", Size: 711649},
		},
		Text: &TextSpec{Dimensions: 384, MaxTokens: 512, Tokenizer: TokenizerWordPiece, Pooling: PoolingCLS, QueryPrefix: "Represent this sentence for searching relevant passages: ", ORTInputs: []string{"input_ids", "attention_mask", "token_type_ids"}, ORTOutput: "last_hidden_state"},
	},
	{
		Name:     FaceModel,
		Kind:     ModelKindFace,
		Revision: FaceRevision,
		Recipe:   FaceRecipe,
		DirName:  FaceModel,
		Engines:  []string{"coreml", "tensorrt-rtx", "cpu"},
		Assets: []Asset{
			{
				Name:   "glintr100.onnx",
				URL:    "https://huggingface.co/fal/AuraFace-v1/resolve/" + FaceRevision + "/glintr100.onnx",
				Digest: "a7933ea5330113b01c9b60351d8f4c33003f145d8470ac5f0e52ee2effe25c60",
				Size:   260694151,
				Engine: "ort",
			},
			{
				Name:   "yunet.onnx",
				URL:    "https://github.com/opencv/opencv_zoo/raw/" + DetectorRevision + "/models/face_detection_yunet/face_detection_yunet_2023mar.onnx",
				Digest: "8f2383e4dd3cfbb4553ea8718107fc0423210dc964f9f4280604804ed2552fa4",
				Size:   232589,
				Engine: "ort",
			},
		},
		Face: &FaceSpec{
			Detector: FaceStageSpec{
				File:         "yunet.onnx",
				Input:        "input",
				Shape:        []int64{1, 3, 640, 640},
				DynamicBatch: false,
			},
			Recognizer: FaceStageSpec{
				File:         "glintr100.onnx",
				Input:        "data",
				Shape:        []int64{1, 3, 112, 112},
				Outputs:      []string{"1333"},
				Dimensions:   512,
				DynamicBatch: true,
			},
		},
	},
}

// Catalog returns copies of all pinned model specifications.
func Catalog() []ModelSpec {
	out := make([]ModelSpec, len(modelCatalog))
	for i, m := range modelCatalog {
		out[i] = cloneModelSpec(m)
	}
	return out
}

// LookupModel resolves a canonical model name or alias in the catalog.
func LookupModel(name string) (ModelSpec, bool) {
	for _, m := range modelCatalog {
		if m.MatchesName(name) {
			return cloneModelSpec(m), true
		}
	}
	return ModelSpec{}, false
}

// TextAliases returns all canonical names and aliases of catalog text models.
func TextAliases() []string {
	var names []string
	for _, m := range modelCatalog {
		if m.Kind != ModelKindText {
			continue
		}
		names = append(names, m.Name)
		names = append(names, m.Aliases...)
	}
	return names
}

// CurrentModelAssets returns the catalog assets for name on the running platform.
func CurrentModelAssets(name string) ([]Asset, bool) {
	spec, ok := LookupModel(name)
	if !ok {
		return nil, false
	}
	return spec.AssetsFor(runtime.GOOS, runtime.GOARCH), true
}

func cloneModelSpec(m ModelSpec) ModelSpec {
	m.Aliases = slices.Clone(m.Aliases)
	m.Assets = slices.Clone(m.Assets)
	m.Engines = slices.Clone(m.Engines)
	if m.Text != nil {
		t := *m.Text
		t.MRL = slices.Clone(t.MRL)
		t.ORTInputs = slices.Clone(t.ORTInputs)
		m.Text = &t
	}
	if m.Face != nil {
		f := *m.Face
		f.Detector.Shape = slices.Clone(f.Detector.Shape)
		f.Detector.Outputs = slices.Clone(f.Detector.Outputs)
		f.Recognizer.Shape = slices.Clone(f.Recognizer.Shape)
		f.Recognizer.Outputs = slices.Clone(f.Recognizer.Outputs)
		m.Face = &f
	}
	return m
}
