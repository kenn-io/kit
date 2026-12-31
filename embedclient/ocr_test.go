package embedclient

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/kit/embedmodel"
)

const ocrAnswer = `{"choices":[{"message":{"content":"hello"},"finish_reason":"stop"}]}`

func ocrPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	require.NoError(t, png.Encode(&buf, image.NewGray(image.Rect(0, 0, 32, 32))))
	return buf.Bytes()
}

func TestReadImage(t *testing.T) {
	var photo bytes.Buffer
	require.NoError(t, jpeg.Encode(&photo, image.NewGray(image.Rect(0, 0, 32, 32)), nil))
	for _, tc := range []struct {
		mime, apiKey, wantAuth string
		data                   []byte
	}{
		{mime: "image/png", data: ocrPNG(t)},
		{mime: "image/jpeg", apiKey: "reader-key", wantAuth: "Bearer reader-key", data: photo.Bytes()},
	} {
		t.Run(tc.mime, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, http.MethodPost, r.Method)
				assert.Equal(t, "/v1/chat/completions", r.URL.Path)
				assert.Equal(t, tc.wantAuth, r.Header.Get("Authorization"))
				body, err := io.ReadAll(r.Body)
				assert.NoError(t, err)
				dataURL := "data:" + tc.mime + ";base64," + base64.StdEncoding.EncodeToString(tc.data)
				assert.JSONEq(t, `{
 "model":"ggml-org/GLM-OCR-GGUF:Q8_0",
 "max_completion_tokens":8192,
 "messages":[{"role":"user","content":[
 {"type":"text","text":"Text Recognition:"},
 {"type":"image_url","image_url":{"url":"`+dataURL+`"}}
 ]}]}`, string(body))
				_, _ = io.WriteString(w, ocrAnswer)
			}))
			t.Cleanup(server.Close)
			baseURL := server.URL + "/v1/"
			var text string
			var err error
			if tc.apiKey == "" {
				text, err = ReadImage(t.Context(), baseURL, tc.data)
			} else {
				text, err = ReadImageWith(t.Context(), ImageReader{BaseURL: baseURL, APIKey: tc.apiKey}, tc.data)
			}
			require.NoError(t, err)
			assert.Equal(t, "hello", text)
		})
	}
}

func TestReadImageReusesConnection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, ocrAnswer)
	}))
	t.Cleanup(server.Close)
	data := ocrPNG(t)
	url := server.URL + "/v1/"
	_, err := ReadImage(t.Context(), url, data)
	require.NoError(t, err)
	var reused atomic.Bool
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) { reused.Store(info.Reused) },
	})
	_, err = ReadImage(ctx, url, data)
	require.NoError(t, err)
	assert.True(t, reused.Load())
}

func TestReadImageWithModel(t *testing.T) {
	const fenced = "```markdown\nhello\n```"
	for _, tc := range []struct {
		name, model, wantModel, wantText, processor string
	}{
		{"default", "", embedassets.OCRModel, "hello", OCRProcessor},
		{"GLM", embedassets.OCRModel, embedassets.OCRModel, "hello", OCRProcessor},
		{"tiny", embedassets.TinyOCRModel, "PaddlePaddle/PP-OCRv6_tiny", fenced, "kennembed/PaddlePaddle/PP-OCRv6_tiny@" + embedassets.TinyOCRRevision},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Model string `json:"model"`
				}
				assert.NoError(t, json.UnmarshalRead(r.Body, &request))
				assert.Equal(t, tc.wantModel, request.Model)
				_, _ = fmt.Fprintf(w, `{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, fenced)
			}))
			t.Cleanup(server.Close)
			reader := ImageReader{BaseURL: server.URL + "/v1", Model: tc.model}
			assert.Equal(t, tc.processor, reader.Processor())
			text, err := ReadImageWith(t.Context(), reader, ocrPNG(t))
			require.NoError(t, err)
			assert.Equal(t, tc.wantText, text)
		})
	}
}

func TestReadImageWithUnsupportedModel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.Fail(t, "sent image to an unsupported reader")
		_, _ = io.WriteString(w, ocrAnswer)
	}))
	t.Cleanup(server.Close)
	reader := ImageReader{BaseURL: server.URL + "/v1", Model: embedassets.VisionModel}
	_, err := ReadImageWith(t.Context(), reader, ocrPNG(t))
	require.ErrorContains(t, err, reader.Model)
	require.ErrorContains(t, err, embedassets.OCRModel)
	require.ErrorContains(t, err, embedassets.TinyOCRModel)
}

func TestReadImageWithPrivateHTTP(t *testing.T) {
	// Stop at the transport without dialing a real private address.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	image := ocrPNG(t)
	reader := ImageReader{BaseURL: "http://10.1.2.3:8080/v1"}
	_, err := ReadImageWith(ctx, reader, image)
	require.ErrorContains(t, err, "plaintext http requires loopback")

	reader.TrustPrivateNetwork = true
	_, err = ReadImageWith(ctx, reader, image)
	require.ErrorIs(t, err, context.Canceled)
}

func TestReadImageResponse(t *testing.T) {
	screenshot := ocrPNG(t)
	for _, tc := range []struct {
		name       string
		data       []byte
		body, want string
	}{
		{"empty", screenshot, `{"choices":[{"message":{"content":""},"finish_reason":"stop"}]}`, ""},
		{"blank image", screenshot, `{"choices":[{"message":{"content":"` + "\\n```markdown\\n\\n```" + `"},"finish_reason":"stop"}]}`, ""},
		{"length", screenshot, `{"choices":[{"message":{"content":"partial"},"finish_reason":"length"}]}`, ""},
		{"no choices", screenshot, `{"choices":[]}`, ""},
		{"null", screenshot, `{"choices":[{"message":{"content":null},"finish_reason":"stop"}]}`, ""},
		{"empty input", nil, "", ""},
		{"WebP", []byte("RIFFxxxxWEBPVP8 "), "", ""},
		{"busy", screenshot, ocrAnswer, "hello"},
		{"cancel", screenshot, "", ""},
		{"too large", screenshot, `{"error":{"code":"input_too_long"}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := calls.Add(1)
				switch tc.name {
				case "busy":
					if attempt == 1 {
						w.Header().Set("Server", "kennembed")
						w.Header().Set("Retry-After", "1")
						w.WriteHeader(http.StatusTooManyRequests)
						_, _ = io.WriteString(w, `{"error":{"code":"rate_limit_exceeded"}}`)
						return
					}
				case "cancel":
					_, _ = io.Copy(io.Discard, r.Body)
					cancel()
					<-r.Context().Done()
					return
				case "too large":
					w.WriteHeader(http.StatusRequestEntityTooLarge)
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(server.Close)
			text, err := ReadImage(ctx, server.URL+"/v1", tc.data)
			assert.Equal(t, tc.want, text)
			switch tc.name {
			case "busy":
				require.NoError(t, err)
				assert.Equal(t, int32(2), calls.Load())
			case "empty input", "WebP":
				require.ErrorIs(t, err, embedmodel.ErrUnsupportedContent)
				require.ErrorContains(t, err, "PNG or JPEG")
				assert.Zero(t, calls.Load())
			case "cancel":
				require.ErrorIs(t, err, context.Canceled)
			case "length":
				require.ErrorIs(t, err, ErrIncompleteOCR)
			case "empty", "blank image":
				require.NoError(t, err)
			case "too large":
				var api *APIError
				require.ErrorAs(t, err, &api)
			default:
				require.Error(t, err)
			}
		})
	}
}
