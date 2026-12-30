package embedclient

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/kit/embedmodel"
)

// OCRProcessor identifies text produced by GLM-OCR
// when the server uses the pinned model revision.
// Change this identity whenever the recognition prompt changes.
const OCRProcessor = "kennembed/" + embedassets.OCRModel + "@" + embedassets.OCRRevision

// ErrIncompleteOCR reports that the reader stopped before finishing the text.
var ErrIncompleteOCR = errors.New("incomplete OCR response")

// ReadImage returns the text in a PNG or JPEG using GLM-OCR at a Kennembed
// /v1 base URL. Only ctx limits how long the read can take.
// For an image without text, the result can be empty or the model's own
// description of the image.
// If the answer runs out of context, ReadImage returns ErrIncompleteOCR and no text.
func ReadImage(ctx context.Context, baseURL string, image []byte) (string, error) {
	return ReadImageWith(ctx, ImageReader{BaseURL: baseURL}, image)
}

// ImageReader configures a Kennembed text recognition endpoint.
type ImageReader struct {
	BaseURL string
	// Model selects GLM-OCR (the default) or PP-OCRv6 tiny.
	Model string
	// APIKey is an optional bearer token sent only to the BaseURL origin.
	APIKey string
	// TrustPrivateNetwork permits plain HTTP beyond loopback as described
	// by embedconfig.CanonicalEndpoint.
	TrustPrivateNetwork bool
}

// Processor identifies the pinned reader that produced the text.
// It returns an empty string for an unknown model.
func (r ImageReader) Processor() string {
	switch r.Model {
	case "", embedassets.OCRModel:
		return OCRProcessor
	case embedassets.TinyOCRModel:
		return "kennembed/" + embedassets.TinyOCRModel + "@" + embedassets.TinyOCRRevision
	default:
		return ""
	}
}

// ReadImageWith works like ReadImage with the supplied endpoint settings.
func ReadImageWith(ctx context.Context, reader ImageReader, image []byte) (string, error) {
	if reader.Processor() == "" {
		return "", fmt.Errorf("unsupported OCR model %q: use %q or %q", reader.Model, embedassets.OCRModel, embedassets.TinyOCRModel)
	}
	mime := http.DetectContentType(image)
	if mime != "image/png" && mime != "image/jpeg" {
		return "", fmt.Errorf("ReadImage accepts only PNG or JPEG: %w", embedmodel.ErrUnsupportedContent)
	}
	base, err := embedconfig.CanonicalEndpoint(reader.BaseURL, reader.TrustPrivateNetwork)
	if err != nil {
		return "", err
	}
	parsed, err := url.Parse(base)
	if err != nil {
		return "", err
	}
	origin, err := embedconfig.Origin(parsed)
	if err != nil {
		return "", err
	}
	c := Client{
		api:         embedconfig.APIKit,
		http:        pinClient(nil, origin, reader.APIKey, 0),
		maxResponse: embedconfig.DefaultMaxResponseBytes,
	}
	dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(image)
	if reader.Model == "" {
		reader.Model = embedassets.OCRModel
	}
	body, err := json.Marshal(map[string]any{
		"model":                 reader.Model,
		"max_completion_tokens": 8192,
		"messages": []map[string]any{{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": "Text Recognition:"},
				{"type": "image_url", "image_url": map[string]string{"url": dataURL}},
			},
		}},
	})
	if err != nil {
		return "", err
	}
	payload, err := retryCall(ctx, c.retry, false, func() ([]byte, error) {
		return c.postJSON(ctx, base+"/chat/completions", body)
	})
	if err != nil {
		return "", publicError(err)
	}
	var response struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content *string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(payload, &response); err != nil || len(response.Choices) != 1 || response.Choices[0].Message.Content == nil {
		return "", errors.New("invalid OCR response")
	}
	choice := response.Choices[0]
	if choice.FinishReason != "stop" {
		return "", ErrIncompleteOCR
	}
	text := *choice.Message.Content
	if reader.Model != embedassets.OCRModel {
		return text, nil
	}
	// GLM-OCR can wrap the entire answer, even for a blank image.
	if body, ok := strings.CutPrefix(strings.TrimSpace(text), "```markdown\n"); ok {
		if content, rest, closed := strings.Cut(body, "\n```"); closed && rest == "" {
			return content, nil
		}
	}
	return text, nil
}
