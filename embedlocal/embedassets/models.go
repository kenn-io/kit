package embedassets

import (
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
)

// ModelKind identifies a pinned catalog model's workload.
type ModelKind string

const (
	ModelKindFace ModelKind = "face"
)

// VisionModel identifies the chat reader and its matching projector.
const VisionModel = "Qwen/Qwen3-VL-2B-Instruct-GGUF:Q8_0"

// OCRModel identifies the GLM-OCR reader and its matching projector.
const OCRModel = "ggml-org/GLM-OCR-GGUF:Q8_0"

// OCRRevision pins the reader and projector used by the bundled server.
const OCRRevision = "65a42de1148dbed2297e922b5dbc7d9b70c36578"

// TinyOCRModel identifies the CPU-only PP-OCRv6 tiny reader.
const TinyOCRModel = "PaddlePaddle/PP-OCRv6_tiny"

// TinyOCRRevision pins the detector and recognizer, in that order.
const TinyOCRRevision = "2ba1506c0380b8f0b03dd142459aac66d4421f6c+2612ab37152ae0a677521bae4e1e3d4fb4cf7c30"

// DefaultTextHFRef is the Hugging Face reference that the Ollama-compatible
// default text model aliases resolve to.
const DefaultTextHFRef = "nomic-ai/nomic-embed-text-v1.5-GGUF:F16"

// Granite30MModel is a compact English text embedding model.
const Granite30MModel = "bartowski/granite-embedding-30m-english-GGUF:F16"

// EmbeddingGemma300MModel is a multilingual text embedding model.
const EmbeddingGemma300MModel = "ggml-org/embeddinggemma-300M-GGUF:Q8_0"

// Nemotron35Embed1BModel is a multilingual text embedding model.
const Nemotron35Embed1BModel = "W4D/Nemotron-3.5-Embed-1B-GGUF:Q4_K_M"

// Nemotron35Embed8BModel is the optional Q4_K_M multilingual text embedding model.
const Nemotron35Embed8BModel = "maternion/Nemotron-3.5-Embed-8B-GGUF:Q4_K_M"

var defaultTextAliases = []string{
	TextModel,
	"nomic-embed-text:latest",
	"nomic-embed-text:v1.5",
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

// ModelSpec is the closed, SHA-256-pinned specification of one catalog model.
// Only face models live in the pinned catalog; text models load any GGUF
// supported by llama.cpp via Hugging Face references or local paths.
type ModelSpec struct {
	Name     string
	Aliases  []string
	Kind     ModelKind
	Revision string
	Recipe   string
	DirName  string
	Assets   []Asset
	Engines  []string
	Face     *FaceSpec
}

// Dir returns the revision-specific cache directory for m under root.
func (m ModelSpec) Dir(root string) string {
	return filepath.Join(root, m.DirName, m.Revision)
}

// AssetsFor returns m's assets applicable to goos/goarch.
func (m ModelSpec) AssetsFor(_, _ string) []Asset {
	return slices.Clone(m.Assets)
}

// MatchesName reports whether name matches m's canonical Name or any Alias.
func (m ModelSpec) MatchesName(name string) bool {
	return name == m.Name || slices.Contains(m.Aliases, name)
}

var modelCatalog = []ModelSpec{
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

// Catalog returns copies of all pinned catalog model specifications.
func Catalog() []ModelSpec {
	out := make([]ModelSpec, len(modelCatalog))
	for i, m := range modelCatalog {
		out[i] = cloneModelSpec(m)
	}
	return out
}

// LookupModel resolves a canonical model name or alias in the pinned catalog.
func LookupModel(name string) (ModelSpec, bool) {
	for _, m := range modelCatalog {
		if m.MatchesName(name) {
			return cloneModelSpec(m), true
		}
	}
	return ModelSpec{}, false
}

// IsFaceModel reports whether name selects a pinned face model.
func IsFaceModel(name string) bool {
	spec, ok := LookupModel(name)
	return ok && spec.Kind == ModelKindFace
}

// TextAliases returns the Ollama-compatible aliases for the default text model.
func TextAliases() []string {
	return slices.Clone(defaultTextAliases)
}

// IsDefaultTextAlias reports whether name is empty or one of the built-in
// default text model aliases.
func IsDefaultTextAlias(name string) bool {
	return name == "" || slices.Contains(defaultTextAliases, name)
}

// ResolveTextModelRef maps built-in default text aliases to DefaultTextHFRef
// and returns any other reference unchanged.
func ResolveTextModelRef(name string) (ref string, isDefault bool) {
	if IsDefaultTextAlias(name) {
		return DefaultTextHFRef, true
	}
	return name, false
}

// CanonicalTextModel returns the single name a text model selector stands for,
// so two spellings of one model compare equal. An empty name or a built-in
// alias becomes DefaultTextHFRef and a local path becomes its absolute path.
// Ollama and Hugging Face references are returned trimmed. It reports an
// error for a name that is not a valid text model selector.
func CanonicalTextModel(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if IsDefaultTextAlias(trimmed) {
		return DefaultTextHFRef, nil
	}
	if IsOllamaRef(trimmed) {
		// Spell out Ollama's implicit host, namespace and tag, so
		// ollama:nomic-embed-text and its full name compare equal.
		n, err := ParseOllamaName(trimmed)
		if err != nil {
			return "", err
		}
		return OllamaPrefix + n.Host + "/" + n.Namespace + "/" + n.Model + ":" + n.Tag, nil
	}
	if path, local, err := LocalModelPath(trimmed); local {
		return path, err
	}
	if !ValidTextModelName(trimmed) {
		return "", fmt.Errorf("invalid text model %q", name)
	}
	return trimmed, nil
}

// IsLocalGGUFPath reports whether ref names a local .gguf file path rather
// than a Hugging Face repository reference.
func IsLocalGGUFPath(ref string) bool {
	trimmed := strings.TrimSpace(ref)
	return len(trimmed) > len(".gguf") && strings.HasSuffix(strings.ToLower(trimmed), ".gguf")
}

// IsValidHFRef reports whether ref has llama.cpp's "<user>/<repo>[:quant]"
// Hugging Face repository format (matching hf_cache::is_valid_repo_id).
func IsValidHFRef(ref string) bool {
	repo, tag, hasColon := strings.Cut(ref, ":")
	if hasColon {
		if tag == "" || strings.ContainsAny(tag, ":/\\ \t\r\n") {
			return false
		}
	}
	return isValidHFRepoID(repo)
}

func isValidHFRepoID(repo string) bool {
	if len(repo) == 0 || len(repo) > 256 {
		return false
	}
	slashes := 0
	special := true
	for i := range len(repo) {
		c := repo[i]
		switch {
		case (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_':
			special = false
		case c == '/' || c == '.' || c == '-':
			if special {
				return false
			}
			if c == '/' {
				slashes++
			}
			special = true
		default:
			return false
		}
	}
	return !special && slashes == 1
}

// ValidTextModelName reports whether name is a supported text model selector:
// a default text alias, an Ollama model reference ("ollama:<name>[:tag]"), a
// local file path (any extension or extensionless blob), or a valid Hugging
// Face reference ("<user>/<repo>[:quant]").
func ValidTextModelName(name string) bool {
	if name == "" || IsFaceModel(name) {
		return false
	}
	if slices.Contains(defaultTextAliases, name) {
		return true
	}
	if IsOllamaRef(name) {
		_, err := ParseOllamaName(name)
		return err == nil
	}
	if _, ok, err := LocalModelPath(name); ok {
		return err == nil
	}
	return IsValidHFRef(name)
}

// CurrentModelAssets returns the pinned catalog assets for name on the running platform.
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
