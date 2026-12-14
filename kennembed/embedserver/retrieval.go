package embedserver

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"strings"

	"golang.org/x/image/draw"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
)

const (
	maxPairBytes  = 20 << 20
	maxPairPixels = 1 << 20
	maxPairEdge   = 4096
)

type pairInput struct {
	Role      embedconfig.Role `json:"role"`
	Type      string           `json:"type"`
	Prefix    string           `json:"prefix,omitzero"`
	MaxBytes  int              `json:"max_bytes,omitzero"`
	MaxPixels int              `json:"max_pixels,omitzero"`
	MaxEdge   int              `json:"max_edge,omitzero"`
}

type pairResponse struct {
	ID            string      `json:"id"`
	Model         string      `json:"model"`
	Dimensions    int         `json:"dimensions"`
	Metric        string      `json:"metric"`
	Normalization string      `json:"normalization"`
	Inputs        []pairInput `json:"inputs"`
}

// Discovery describes a configured recipe without opening files or contacting
// a provider. Availability is checked against the pinned bytes on first use.
func (h *handler) describePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeError(w, 405, "method_not_allowed", "GET required")
		return
	}
	p, ok := h.pairs[strings.TrimPrefix(r.URL.Path, "/v1/models/")]
	if !ok {
		writeError(w, 404, "model_not_found", "unknown model pair")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.MarshalWrite(w, pairResponse{
		ID: p.Name, Model: p.id, Dimensions: pairWidth, Metric: "cosine", Normalization: "unit_length",
		Inputs: []pairInput{
			{Role: embedconfig.RoleQuery, Type: "text", Prefix: queryPrefix},
			{Role: embedconfig.RoleDocument, Type: "text", Prefix: documentPrefix},
			{Role: embedconfig.RoleDocument, Type: "image/jpeg", MaxBytes: maxPairBytes, MaxPixels: maxPairPixels, MaxEdge: maxPairEdge},
		},
	})
}

func (p modelPair) admit(id string, dims int, inputs []embedclient.Input) (int, *admissionFailure) {
	_, digest, _ := strings.Cut(id, "@")
	if !pairDigest.MatchString(digest) {
		return 0, &admissionFailure{400, "invalid_request", "use the bound model ID from GET /v1/models/" + p.Name}
	}
	if id != p.id {
		return 0, &admissionFailure{409, "vector_space_mismatch", "the configured model pair differs from the indexed model"}
	}
	if dims != 0 && dims != pairWidth {
		return 0, &admissionFailure{400, "invalid_request", "model pair requires 768 dimensions"}
	}
	if failure := validateInputs(inputs); failure != nil {
		return 0, failure
	}
	for _, in := range inputs {
		if in.Text != "" {
			prefix := documentPrefix
			if in.Role == embedconfig.RoleQuery {
				prefix = queryPrefix
			}
			text, ok := strings.CutPrefix(in.Text, prefix)
			if !ok || embedmodel.BlankText(text) || strings.HasPrefix(text, queryPrefix) || strings.HasPrefix(text, documentPrefix) {
				return 0, &admissionFailure{400, "invalid_request", "supply the role prefix exactly once followed by text"}
			}
			continue
		}
		if in.Role != embedconfig.RoleDocument || in.MediaType != "image/jpeg" {
			return 0, &admissionFailure{415, "unsupported_content", "send a JPEG preview as a document"}
		}
		if len(in.Data) > maxPairBytes {
			return 0, &admissionFailure{413, "input_too_long", "reduce JPEG size to 20 MiB or less"}
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(in.Data))
		if err != nil || cfg.Height <= 0 || cfg.Width <= 0 {
			return 0, &admissionFailure{400, "invalid_request", "invalid JPEG preview"}
		}
		if cfg.Width > maxPairEdge || cfg.Height > maxPairEdge || cfg.Width > maxPairPixels/cfg.Height {
			return 0, &admissionFailure{413, "input_too_long", "reduce the preview to 1048576 pixels and 4096 per edge"}
		}
	}
	return pairWidth, nil
}

// Key both runtimes by the bound ID. A standalone text model loaded earlier
// from the same path may hold different bytes.
func (m *models) loadPair(ctx context.Context, p modelPair) (*model, *ort, error) {
	slot, err := m.getOrCreateTextSlot(ctx, p.id)
	if err != nil {
		return nil, nil, err
	}
	select {
	case slot.lock <- struct{}{}:
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
	defer func() { <-slot.lock }()
	m.slotsMu.Lock()
	closed := m.closed
	m.slotsMu.Unlock()
	if closed {
		return nil, nil, errModelsClosed
	}
	if slot.model != nil {
		return slot.model, slot.vision, nil
	}
	if err := m.loads.acquire(ctx); err != nil {
		return nil, nil, err
	}
	defer m.loads.release()
	text, vision, err := p.resolve(ctx, m.dir, m.library, true)
	if err != nil {
		return nil, nil, err
	}
	env := m.env
	env.modelFile = text
	t, err := openTextModelWithEnv(ctx, env)
	if err != nil {
		return nil, nil, err
	}
	pooled, ok := t.runtime.(interface{ meanPooled() bool })
	if !ok || !pooled.meanPooled() || t.dimensions() != pairWidth {
		return nil, nil, errors.Join(errors.New("pair requires a 768-wide mean-pooled text encoder"), t.Close())
	}
	env.modelFile, env.coreMLUnits = vision, coreMLRecognizerUnits
	v, err := openFaceRuntime(ctx, env)
	if err != nil {
		return nil, nil, errors.Join(err, t.Close())
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, errors.Join(err, t.Close(), v.Close())
	}
	m.installText(slot, p.id, t)
	v.gpu = m.gpu
	slot.vision = v
	return t, v, nil
}

var errPairJPEG = errors.New("invalid JPEG preview")

func (h *handler) encodePair(ctx context.Context, p modelPair, inputs []embedclient.Input) ([][]float32, error) {
	var texts []string
	positions := make([]int, 0, len(inputs))
	for i, in := range inputs {
		if in.Text != "" {
			texts = append(texts, in.Text)
			positions = append(positions, i)
		}
	}
	var single image.Image
	if len(texts) != len(inputs) {
		// Hold one decoded preview at a time across faces and image retrieval.
		select {
		case h.previews <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-h.previews }()
		// A valid header can still precede a truncated JPEG. Check the full
		// batch before inference. Retain the decoded image for single previews.
		for _, in := range inputs {
			if in.Text != "" {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			img, err := jpeg.Decode(bytes.NewReader(in.Data))
			if err != nil {
				return nil, errPairJPEG
			}
			if len(inputs)-len(texts) == 1 {
				single = img
			}
		}
	}
	m, ok := h.engine.(*models)
	if !ok {
		return nil, &modelLoadError{errors.New("pair runtime unavailable")}
	}
	t, v, err := m.loadPair(ctx, p)
	if err != nil {
		return nil, &modelLoadError{err}
	}
	out := make([][]float32, len(inputs))
	// Check the text token budget before running any image inference.
	if len(texts) > 0 {
		vectors, _, err := t.embedAll(ctx, texts)
		if err != nil {
			return nil, err
		}
		if len(vectors) != len(positions) {
			return nil, errors.New("unexpected text vector count")
		}
		for i, vec := range vectors {
			if len(vec) != pairWidth {
				return nil, fmt.Errorf("unexpected text vector width %d", len(vec))
			}
			out[positions[i]] = vec
		}
	}
	for i, in := range inputs {
		if in.Text != "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		img := single
		if img == nil {
			img, err = jpeg.Decode(bytes.NewReader(in.Data))
			if err != nil {
				return nil, errPairJPEG
			}
		}
		out[i], err = h.encodePreview(ctx, v, img)
		if err != nil {
			return nil, err
		}
	}
	if err := normalizeVectors(out, pairWidth, false); err != nil {
		return nil, err
	}
	return out, nil
}

func (h *handler) encodePreview(ctx context.Context, v *ort, img image.Image) ([]float32, error) {
	select {
	case h.gate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-h.gate }()
	pixels := nomicPixels(img)
	// Preallocate the exact float tensor. ORT rejects a configured model with
	// another output shape or type before Go reads the CLS vector.
	out, err := v.runFloat(ctx, "pixel_values", []int64{1, 3, 224, 224}, pixels, []string{"last_hidden_state"}, []int{pairWidth}, []int64{1, 197, pairWidth})
	if err != nil {
		return nil, &modelLoadError{err}
	}
	return out[0], nil
}

// Nomic Vision v1.5 preprocessor_config.json specifies a square bicubic
// resize, followed by RGB rescaling and channel normalization in NCHW order.
func nomicPixels(img image.Image) []float32 {
	const side = 224
	resized := image.NewRGBA(image.Rect(0, 0, side, side))
	draw.CatmullRom.Scale(resized, resized.Bounds(), img, img.Bounds(), draw.Src, nil)
	mean := [3]float64{0.48145466, 0.4578275, 0.40821073}
	std := [3]float64{0.26862954, 0.26130258, 0.27577711}
	pixels := make([]float32, 3*side*side)
	for c := range mean {
		for i := range side * side {
			pixels[c*side*side+i] = float32((float64(resized.Pix[i*4+c])/255 - mean[c]) / std[c])
		}
	}
	return pixels
}
