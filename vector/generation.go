package vector

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
)

// Generation identifies an embedding model configuration. Two pieces of
// content embedded under generations with the same Fingerprint share a
// vector space; a different fingerprint means the caller should treat the
// vectors as a new generation and re-embed.
//
// Every field that affects the vector space must be exported and JSON
// encodable so Fingerprint accounts for it automatically. A field that
// must not affect identity has to be tagged json:"-".
type Generation struct {
	// Model names the embedding model, e.g. "text-embedding-3-small".
	Model string `json:"model,omitempty"`
	// Dimensions is the length of the vectors the model emits.
	Dimensions int `json:"dimensions,omitempty"`
	// Params holds any additional knobs that change the vector space,
	// such as a pooling mode or prompt template.
	Params map[string]string `json:"params,omitempty"`
	// Metric selects how the generation ranks vectors. The zero value and
	// MetricCosine are the same metric and produce the same fingerprint.
	Metric Metric `json:"metric,omitempty"`
}

// Metric names the distance a generation ranks by.
type Metric string

const (
	// MetricCosine ranks by cosine distance. Hit.Score is cosine similarity.
	MetricCosine Metric = "cosine"
	// MetricL2 ranks by Euclidean distance. Hit.Score is the negated
	// distance, so higher scores are still closer.
	MetricL2 Metric = "l2"
	// MetricInnerProduct ranks by inner product, largest first. Hit.Score
	// is the inner product.
	MetricInnerProduct Metric = "inner_product"
)

// ErrUnsupportedMetric reports a metric name this package does not know.
var ErrUnsupportedMetric = errors.New("vector: unsupported metric")

// Canonical returns the metric's stored name, mapping the zero value to
// MetricCosine. An unknown name is an error wrapping ErrUnsupportedMetric.
func (m Metric) Canonical() (Metric, error) {
	switch m {
	case "", MetricCosine:
		return MetricCosine, nil
	case MetricL2, MetricInnerProduct:
		return m, nil
	default:
		return "", fmt.Errorf("%w %q", ErrUnsupportedMetric, string(m))
	}
}

// ScoreFromDistance converts a backend ranking distance into Hit.Score.
// Distance is the cosine distance, the Euclidean distance, or the negated
// inner product, so lower distances are closer under every metric. A NaN or
// infinite result is an error wrapping ErrNonFinite.
func (m Metric) ScoreFromDistance(distance float64) (float32, error) {
	canonical, err := m.Canonical()
	if err != nil {
		return 0, err
	}
	score := -distance
	if canonical == MetricCosine {
		score = 1 - distance
	}
	stored := float32(score)
	if math.IsNaN(float64(stored)) || math.IsInf(float64(stored), 0) {
		return 0, ErrNonFinite
	}
	return stored, nil
}

// Fingerprint returns a stable identifier derived from every field that
// affects the vector space. Callers persist it alongside stored vectors
// and compare it to decide whether a new generation is required.
//
// It is built to be stable across future changes to this type:
//
//   - It encodes the struct itself, so a field added later participates
//     automatically rather than being silently excluded — the failure
//     mode that would let two distinct vector spaces share a fingerprint.
//   - It then re-encodes through a generic value, and encoding/json sorts
//     object keys at every level, so neither struct field order nor map
//     insertion order affects the hash.
//   - Decoding with UseNumber preserves numeric tokens exactly, so no
//     field loses precision through float64.
//   - omitempty drops zero-valued fields, so adding an unused field never
//     shifts an existing generation's fingerprint. MetricCosine is encoded
//     as the zero value for the same reason.
//
// All values are JSON encodable, so the marshal and decode errors are
// unreachable.
func (g Generation) Fingerprint() string {
	if g.Metric == MetricCosine {
		g.Metric = ""
	}
	raw, _ := json.Marshal(g) //nolint:errchkjson // Generation holds only JSON-encodable fields

	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	_ = dec.Decode(&generic)

	canonical, _ := json.Marshal(generic) //nolint:errchkjson // generic was produced by decoding valid JSON
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:8])
}
