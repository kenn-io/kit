package embedclient_test

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

var eight = []string{"a", "b", "c", "d", "e", "f", "g", "h"}

// hintServer records the input count of each text embedding request and
// replies with the configured Kit-Batch-Items header sequence.
type hintServer struct {
	mu        sync.Mutex
	sizes     []int
	headers   []string
	failFirst bool
	faces     http.HandlerFunc
}

func (s *hintServer) nextHeader(call int) string {
	if len(s.headers) == 0 {
		return ""
	}
	if call < len(s.headers) {
		return s.headers[call]
	}
	return s.headers[len(s.headers)-1]
}

func (s *hintServer) handler(t *testing.T, api embedconfig.API) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/faces" && s.faces != nil {
			s.faces(w, r)
			return
		}
		body := readBody(t, r)
		key := "input"
		if api == embedconfig.APIKit {
			key = "inputs"
		}
		inputs, _ := body[key].([]any)
		s.mu.Lock()
		call := len(s.sizes)
		s.sizes = append(s.sizes, len(inputs))
		fail := s.failFirst && call == 0
		header := s.nextHeader(call)
		s.mu.Unlock()
		if header != "" {
			w.Header().Set(embedclient.BatchItemsHeader, header)
		}
		if fail {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, len(inputs))
		for i := range inputs {
			data[i] = map[string]any{"index": i, "embedding": []float64{1, 0}}
		}
		writeJSON(t, w, map[string]any{"data": data})
	})
}

func hintClient(t *testing.T, s *hintServer, api embedconfig.API, batchItems int) *embedclient.Client {
	t.Helper()
	srv := httptest.NewServer(s.handler(t, api))
	t.Cleanup(srv.Close)
	client, err := embedclient.New(embedclient.Options{
		Model:      unitModel(),
		Deployment: embedconfig.Deployment{API: api, BaseURL: srv.URL + "/v1"},
		Batch:      embedconfig.Batch{Items: batchItems},
	})
	require.NoError(t, err)
	return client
}

func TestBatchHintAppliesFromFirstSuccess(t *testing.T) {
	for name, tc := range map[string]struct {
		api        embedconfig.API
		batchItems int
		headers    []string
		calls      [][]string
		want       []int
	}{
		"without header keeps configured batch": {
			batchItems: 8,
			calls:      [][]string{eight, eight},
			want:       []int{8, 8},
		},
		"openai hint 1 shrinks remaining batches in same and later calls": {
			batchItems: 8,
			headers:    []string{"1"},
			calls:      [][]string{append(append([]string(nil), eight...), "i", "j"), {"k", "l"}},
			want:       []int{8, 1, 1, 1, 1},
		},
		"kit endpoint follows hint 1": {
			api:        embedconfig.APIKit,
			batchItems: 4,
			headers:    []string{"1"},
			calls:      [][]string{{"a", "b", "c", "d", "e", "f"}},
			want:       []int{4, 1, 1},
		},
		"hint above Batch.Items never raises cap": {
			batchItems: 4,
			headers:    []string{"16"},
			calls:      [][]string{eight},
			want:       []int{4, 4},
		},
		"later reply changes hint": {
			batchItems: 8,
			headers:    []string{"1", "3"},
			calls:      [][]string{{"a", "b"}, {"c", "d", "e", "f"}},
			want:       []int{2, 1, 3},
		},
		"non-positive or invalid headers are ignored": {
			batchItems: 4,
			headers:    []string{"0", "-2", "abc"},
			calls:      [][]string{eight, eight},
			want:       []int{4, 4, 4, 4},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := &hintServer{headers: tc.headers}
			client := hintClient(t, s, tc.api, tc.batchItems)
			for _, inputs := range tc.calls {
				_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, inputs)
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, s.sizes)
		})
	}
}

// A 200 whose body is cut off teaches the hint and then fails with a
// retryable transport error. The retry must follow the new hint.
func TestBatchHintAppliesToRetries(t *testing.T) {
	var (
		mu    sync.Mutex
		sizes []int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inputs, _ := readBody(t, r)["input"].([]any)
		mu.Lock()
		first := len(sizes) == 0
		sizes = append(sizes, len(inputs))
		mu.Unlock()
		w.Header().Set(embedclient.BatchItemsHeader, "1")
		if first {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"data":`))
			return
		}
		data := make([]map[string]any, len(inputs))
		for i := range inputs {
			data[i] = map[string]any{"index": i, "embedding": []float64{1, 0}}
		}
		writeJSON(t, w, map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	client, err := embedclient.New(embedclient.Options{
		Model:      unitModel(),
		Deployment: embedconfig.Deployment{API: embedconfig.APIOpenAI, BaseURL: srv.URL + "/v1"},
		Batch:      embedconfig.Batch{Items: 8},
		Retry:      embedclient.Retry{MaxAttempts: 3, InitialBackoff: 1},
	})
	require.NoError(t, err)

	vectors, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, eight)
	require.NoError(t, err)
	assert.Len(t, vectors, len(eight))
	assert.Equal(t, []int{8, 1, 1, 1, 1, 1, 1, 1, 1}, sizes)
}

func TestBatchHintIgnoredOnErrorAndFaceResponses(t *testing.T) {
	t.Run("non-2xx response", func(t *testing.T) {
		s := &hintServer{headers: []string{"1", ""}, failFirst: true}
		client := hintClient(t, s, embedconfig.APIOpenAI, 8)
		_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
		require.Error(t, err)
		_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
		require.NoError(t, err)
		assert.Equal(t, []int{2, 2}, s.sizes)
	})

	t.Run("face response", func(t *testing.T) {
		s := &hintServer{
			faces: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set(embedclient.BatchItemsHeader, "1")
				writeJSON(t, w, map[string]any{
					"model": embedclient.FaceModel, "revision": embedclient.FaceRevision, "recipe": embedclient.FaceRecipe,
					"data": []map[string]any{{"index": 0, "embedding": nil}},
				})
			},
		}
		client := hintClient(t, s, embedconfig.APIOpenAI, 8)
		_, err := client.EmbedFaces(t.Context(), []byte("preview"), []embedclient.FaceBox{{Width: 1, Height: 1}})
		require.NoError(t, err)
		_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, eight)
		require.NoError(t, err)
		assert.Equal(t, []int{8}, s.sizes)
	})
}
