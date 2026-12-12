package embedserver

import (
	"bytes"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

func sendPair(t *testing.T, local *Local, id string, dims int, inputs ...embedclient.Input) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(kitRequest{Model: id, Dimensions: dims, Inputs: inputs})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	localModelHandler(local).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/embed", bytes.NewReader(raw)))
	return w
}

func pairJPEG(t *testing.T, img image.Image) embedclient.Input {
	t.Helper()
	var b bytes.Buffer
	require.NoError(t, jpeg.Encode(&b, img, nil))
	return embedclient.Input{Role: embedconfig.RoleDocument, MediaType: "image/jpeg", Data: b.Bytes()}
}

func TestPairAdmission(t *testing.T) {
	var opts Options
	require.NoError(t, opts.SetModelPairs(nil, ""))
	local := newLocal(&fakeEngine{dims: 2})
	local.h.pairs = opts.pairs
	w := httptest.NewRecorder()
	local.h.describePair(w, httptest.NewRequestWithContext(t.Context(), "GET", "/v1/models/"+nomicPair, nil))
	require.Equal(t, 200, w.Code)
	var d pairResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &d))
	require.Equal(t, 768, d.Dimensions)
	require.Len(t, d.Inputs, 3)
	require.Equal(t, "search_query: ", d.Inputs[0].Prefix)
	require.Equal(t, "image/jpeg", d.Inputs[2].Type)
	q := embedclient.Input{Role: embedconfig.RoleQuery, Text: "search_query: snow"}
	img := pairJPEG(t, image.NewGray(image.Rect(0, 0, 8, 8)))
	truncated := img
	truncated.Data = img.Data[:len(img.Data)-4]
	big := pairJPEG(t, image.NewGray(image.Rect(0, 0, 1025, 1024)))
	for _, tc := range []struct {
		name, id string
		dims     int
		in       embedclient.Input
		status   int
		code     string
	}{
		{"unbound", nomicPair, 0, img, 400, "invalid_request"},
		{"stale image", nomicPair + "@" + strings.Repeat("a", 64), 0, img, 409, "vector_space_mismatch"},
		{"stale text", nomicPair + "@" + strings.Repeat("a", 64), 768, q, 409, "vector_space_mismatch"},
		{"short width", d.Model, 512, img, 400, "invalid_request"},
		{"oversized", d.Model, 0, big, 413, "input_too_long"},
		{"unsupported", d.Model, 0, embedclient.Input{Role: "document", MediaType: "image/png", Data: img.Data}, 415, "unsupported_content"},
		{"image query", d.Model, 0, embedclient.Input{Role: "query", MediaType: "image/jpeg", Data: img.Data}, 415, "unsupported_content"},
		{"truncated", d.Model, 0, truncated, 400, "invalid_request"},
		{"malformed", d.Model, 0, embedclient.Input{Role: "document", MediaType: "image/jpeg", Data: []byte("broken")}, 400, "invalid_request"},
		{"wrong prefix", d.Model, 0, embedclient.Input{Role: "document", Text: q.Text}, 400, "invalid_request"},
		{"duplicate prefix", d.Model, 0, embedclient.Input{Role: "query", Text: queryPrefix + q.Text}, 400, "invalid_request"},
		{"valid but unavailable", d.Model, 768, img, 424, "model_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := sendPair(t, local, tc.id, tc.dims, q, tc.in)
			assert.Equal(t, tc.status, w.Code)
			var reply kitError
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &reply))
			assert.Equal(t, tc.code, reply.Error.Code)
		})
	}
}

func TestNativePairRetrieval(t *testing.T) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	vision := os.Getenv("KIT_EMBED_TEST_VISION")
	if vision == "" {
		t.Skip("set KIT_EMBED_TEST_VISION to the Nomic v1.5 ONNX file alongside the native text test settings")
	}
	require.NotEmpty(t, dir)
	require.NotEmpty(t, library)
	var opts Options
	require.NoError(t, opts.SetModelPairs(nil, ""))
	custom := opts.pairs[nomicPair].ModelPair
	custom.Name = "test-pair"
	custom.Text, custom.Vision = nativeTextModelPath(dir), vision
	require.NoError(t, opts.SetModelPairs([]ModelPair{custom}, ""))
	m, err := openModelsContext(t.Context(), t.TempDir(), library, "", io.Discard)
	require.NoError(t, err)
	local := newLocal(m)
	defer func() { require.NoError(t, local.Close()) }()
	local.h.pairs = opts.pairs
	id := opts.pairs[custom.Name].id
	var inputs []embedclient.Input
	for _, name := range []string{"France", "Germany"} {
		img := image.NewRGBA(image.Rect(0, 0, 300, 200))
		for y := range 200 {
			for x := range 300 {
				c := []color.RGBA{{0, 43, 123, 255}, {255, 255, 255, 255}, {198, 0, 40, 255}}[x/100]
				if name == "Germany" {
					c = []color.RGBA{{0, 0, 0, 255}, {198, 0, 40, 255}, {255, 209, 0, 255}}[y*3/200]
				}
				img.SetRGBA(x, y, c)
			}
		}
		inputs = append(inputs, pairJPEG(t, img), embedclient.Input{Role: "query", Text: "search_query: the national flag of " + name})
	}
	w := sendPair(t, local, id, 0, inputs...)
	require.Equal(t, 200, w.Code, w.Body.String())
	var got struct {
		Model string
		Data  []struct {
			Index     int
			Embedding []float32
		}
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
	require.Equal(t, id, got.Model)
	require.Len(t, got.Data, 4)
	dot := func(i, j int) float64 {
		var score float64
		for k, x := range got.Data[i].Embedding {
			score += float64(x) * float64(got.Data[j].Embedding[k])
		}
		return score
	}
	for i, r := range got.Data {
		require.Equal(t, i, r.Index)
		require.Len(t, r.Embedding, 768)
		assert.InDelta(t, 1, dot(i, i), 1e-5)
	}
	assert.Greater(t, dot(1, 0), dot(1, 2))
	assert.Greater(t, dot(3, 2), dot(3, 0))

	// The ordinary Kit client sends media separately and applies text prefixes.
	server := httptest.NewServer(localModelHandler(local))
	defer server.Close()
	client, err := embedclient.New(embedclient.Options{
		Model:      embedconfig.Model{Name: id, Dimensions: 768, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationL2},
		Roles:      embedconfig.Roles{QueryPrefix: queryPrefix, DocumentPrefix: documentPrefix},
		Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: server.URL},
	})
	require.NoError(t, err)
	separate, err := client.EmbedInputs(t.Context(), []embedclient.Input{inputs[0], {Role: "query", Text: "the national flag of France"}})
	require.NoError(t, err)
	require.Len(t, separate, 2)
	for i, vec := range separate {
		var similarity float64
		for k, x := range vec {
			similarity += float64(x) * float64(got.Data[i].Embedding[k])
		}
		assert.Greater(t, similarity, 0.9999)
	}
}
