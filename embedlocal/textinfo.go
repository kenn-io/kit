package embedlocal

import (
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/internal/embedassets"
)

// Hardware labels identify the machines used for projected indexing times.
const (
	HardwareCPU   = "AMD EPYC 7763, one CPU core"
	HardwareT600  = "NVIDIA T600, 4 GB"
	HardwareA4000 = "NVIDIA RTX A4000, 16 GB"
	HardwareM4    = "Apple M4, 24 GB"
)

// IndexTime holds display-only projected lab measurements for a 50,000-chunk index.
// GPUs that ran out of memory are omitted.
type IndexTime struct {
	Hardware string
	Duration time.Duration
}

// TextInfo describes a built-in text model. MaxTokens is the provider's
// recommended input limit; the server may accept more.
type TextInfo struct {
	Name, Title, Languages      string
	Dimensions, MaxTokens       int
	QueryPrefix, DocumentPrefix string
	DownloadBytes               int64
}

// TextModelOffer describes a built-in model offered for selection.
type TextModelOffer struct {
	TextInfo
	IndexTimes []IndexTime
}

// Nomic remains available for lookup but is not in the offered list.
var textModels = []TextModelOffer{
	{TextInfo{Name: TextModel, Title: "Nomic Embed Text v1.5", Languages: "English", Dimensions: 768, MaxTokens: 2048, QueryPrefix: "search_query: ", DocumentPrefix: "search_document: ", DownloadBytes: defaultModelDownloadBytes}, []IndexTime{{HardwareCPU, 1350 * time.Minute}, {HardwareT600, 384 * time.Minute}, {HardwareA4000, 534 * time.Second}, {HardwareM4, 1068 * time.Second}}},
	{TextInfo{Name: Granite30MModel, Title: "Granite 30M", Languages: "English", Dimensions: 384, MaxTokens: 512, DownloadBytes: granite30MDownloadBytes}, []IndexTime{{HardwareCPU, 144 * time.Minute}, {HardwareT600, 2442 * time.Second}, {HardwareA4000, 552 * time.Second}, {HardwareM4, 234 * time.Second}}},
	{TextInfo{Name: EmbeddingGemma300MModel, Title: "EmbeddingGemma 300M", Languages: "100+ languages", Dimensions: 768, MaxTokens: 2048, QueryPrefix: "task: search result | query: ", DocumentPrefix: "title: none | text: ", DownloadBytes: embeddingGemma300MDownloadBytes}, []IndexTime{{HardwareCPU, 654 * time.Minute}, {HardwareT600, 216 * time.Minute}, {HardwareA4000, 510 * time.Second}, {HardwareM4, 870 * time.Second}}},
	{TextInfo{Name: Nemotron35Embed1BModel, Title: "Nemotron 3.5 Embed 1B", Languages: "26+ languages", Dimensions: 2048, MaxTokens: 32768, QueryPrefix: "query: ", DocumentPrefix: "passage: ", DownloadBytes: nemotron35Embed1BDownloadBytes}, []IndexTime{{HardwareCPU, 3606 * time.Minute}, {HardwareT600, 606 * time.Minute}, {HardwareA4000, 1434 * time.Second}, {HardwareM4, 102 * time.Minute}}},
	{TextInfo{Name: Nemotron35Embed8BModel, Title: "Nemotron 3.5 Embed 8B", Languages: "26+ languages", Dimensions: 4096, MaxTokens: 32768, QueryPrefix: "query: ", DocumentPrefix: "passage: ", DownloadBytes: nemotron35Embed8BDownloadBytes}, []IndexTime{{HardwareCPU, 28116 * time.Minute}, {HardwareA4000, 66 * time.Minute}, {HardwareM4, 846 * time.Minute}}},
}

// TextInfoFor returns facts for a built-in text model. An empty name and the
// Nomic aliases return Nomic's facts. Pass the selected model's name, such as
// Granite30MModel, when using another model, including when Options.DefaultModel
// selects it.
func TextInfoFor(name string) (TextInfo, bool) {
	name = strings.TrimSpace(name)
	if embedassets.IsDefaultTextAlias(name) || name == embedassets.DefaultTextHFRef {
		name = TextModel
	}
	for _, info := range textModels {
		if info.Name == name {
			return info.TextInfo, true
		}
	}
	return TextInfo{}, false
}

// TextModels returns the offered models in display order, with independent copies.
func TextModels() []TextModelOffer {
	models := slices.Clone(textModels[1:])
	for i := range models {
		models[i].IndexTimes = slices.Clone(models[i].IndexTimes)
	}
	return models
}
