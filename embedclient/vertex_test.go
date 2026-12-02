package embedclient_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
)

func TestVertexPredict(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		assert.Equal(t, "/publishers/google/models/gemini-embedding-001:predict", r.URL.Path)
		assert.Equal(t, map[string]any{
			"instances": []any{
				map[string]any{"content": "doc: alpha!", "task_type": "RETRIEVAL_DOCUMENT"},
				map[string]any{"content": "query: beta?", "task_type": "RETRIEVAL_QUERY"},
			},
			"parameters": map[string]any{"outputDimensionality": float64(2), "autoTruncate": false},
		}, readBody(t, r))
		writeJSON(t, w, map[string]any{"predictions": []any{
			map[string]any{"embeddings": map[string]any{"values": []float64{3, 4}}},
			map[string]any{"embeddings": map[string]any{"values": []float64{0, 1}}},
		}})
	}))
	t.Cleanup(server.Close)
	model := unitModel()
	model.Name = "gemini-embedding-001"
	model.Normalization = embedconfig.NormalizationL2
	client, err := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{BaseURL: server.URL + "/publishers/google/models", API: embedconfig.APIVertex}, Roles: embedconfig.Roles{DocumentPrefix: "doc: ", DocumentSuffix: "!", QueryPrefix: "query: ", QuerySuffix: "?"}})
	require.NoError(t, err)
	vectors, err := client.Embed(t.Context(), []embedmodel.Content{{Role: embedconfig.RoleDocument, Text: "alpha"}, {Role: embedconfig.RoleQuery, Text: "beta"}})
	require.NoError(t, err)
	require.Len(t, vectors, 2)
	assert.InDeltaSlice(t, []float32{0.6, 0.8}, vectors[0], 1e-6)
	assert.Equal(t, []float32{0, 1}, vectors[1])
	assert.Equal(t, 1, calls)
}

func TestVertexBatchEmbedContents(t *testing.T) {
	for _, name := range []string{"gemini-embedding-2", "gemini-embedding-2-preview"} {
		t.Run(name, func(t *testing.T) {
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				assert.Equal(t, "/publishers/google/models/"+name+":batchEmbedContents", r.URL.Path)
				config := map[string]any{"outputDimensionality": float64(2), "autoTruncate": false}
				assert.Equal(t, map[string]any{"requests": []any{
					map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "doc: alpha"}}}, "embedContentConfig": config},
					map[string]any{"content": map[string]any{"parts": []any{map[string]any{"text": "query: beta"}}}, "embedContentConfig": config},
				}}, readBody(t, r))
				writeJSON(t, w, map[string]any{
					"embeddings":    []any{map[string]any{"values": []float64{3, 4}}, map[string]any{"values": []float64{0, 1}}},
					"usageMetadata": map[string]any{"promptTokenCount": 4},
				})
			}))
			t.Cleanup(server.Close)
			model := unitModel()
			model.Name = name
			model.Normalization = embedconfig.NormalizationL2
			client, err := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{BaseURL: server.URL + "/publishers/google/models", API: embedconfig.APIVertex}, Roles: embedconfig.Roles{DocumentPrefix: "doc: ", QueryPrefix: "query: "}})
			require.NoError(t, err)
			vectors, err := client.Embed(t.Context(), []embedmodel.Content{{Role: embedconfig.RoleDocument, Text: "alpha"}, {Role: embedconfig.RoleQuery, Text: "beta"}})
			require.NoError(t, err)
			require.Len(t, vectors, 2)
			assert.InDeltaSlice(t, []float32{0.6, 0.8}, vectors[0], 1e-6)
			assert.Equal(t, []float32{0, 1}, vectors[1])
			assert.Equal(t, 1, calls)
		})
	}
}

// Vertex rejects a :batchEmbedContents input over the token limit with this
// 400 when autoTruncate is false. The batch is split until the long input is
// alone, and the error reports it as an input rejection.
func TestVertexBatchEmbedContentsInputTooLong(t *testing.T) {
	var sizes []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests := readBody(t, r)["requests"].([]any)
		sizes = append(sizes, len(requests))
		embeddings := make([]any, len(requests))
		for i, request := range requests {
			text := request.(map[string]any)["content"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"]
			if text == "long" {
				w.WriteHeader(http.StatusBadRequest)
				writeJSON(t, w, map[string]any{"error": map[string]any{"code": 400, "status": "INVALID_ARGUMENT", "message": fmt.Sprintf("The input text at index %d exceeds the maximum number of tokens this model can process (8192), and auto_truncate has been set to false so the input cannot be processed. Actual token count: 60890", i)}})
				return
			}
			embeddings[i] = map[string]any{"values": []float64{1, 0}}
		}
		writeJSON(t, w, map[string]any{"embeddings": embeddings})
	}))
	t.Cleanup(server.Close)
	model := unitModel()
	model.Name = "gemini-embedding-2"
	client, err := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{BaseURL: server.URL + "/publishers/google/models", API: embedconfig.APIVertex}, Roles: embedconfig.Roles{DocumentFormatter: "titled"}})
	require.NoError(t, err)
	vectors, err := client.EncodeFunc(embedconfig.RoleDocument)(t.Context(), []string{"a", "b", "long", "c"})
	var apiErr *embedclient.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, embedclient.ReasonInputTooLong, apiErr.Reason)
	assert.True(t, apiErr.InputRejected())
	assert.Nil(t, vectors)
	assert.Equal(t, []int{4, 2, 2, 1}, sizes)
}

func TestVertex413SplitsInvalidRequestResponse(t *testing.T) {
	var sizes []int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests := readBody(t, r)["requests"].([]any)
		sizes = append(sizes, len(requests))
		if len(requests) > 1 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_request","message":"request body too large"}}`))
			return
		}
		text := requests[0].(map[string]any)["content"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"].(string)
		writeJSON(t, w, map[string]any{"embeddings": []any{map[string]any{"values": []float64{float64(text[0]), 1}}}})
	}))
	t.Cleanup(server.Close)
	model := unitModel()
	model.Name = "gemini-embedding-2"
	model.Normalization = embedconfig.NormalizationNone
	client, err := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{BaseURL: server.URL + "/publishers/google/models", API: embedconfig.APIVertex}, Roles: embedconfig.Roles{DocumentFormatter: "titled"}})
	require.NoError(t, err)
	vectors, err := client.EncodeFunc(embedconfig.RoleDocument)(t.Context(), []string{"a", "b"})
	require.NoError(t, err)
	assert.Equal(t, [][]float32{{97, 1}, {98, 1}}, vectors)
	assert.Equal(t, []int{2, 1, 1}, sizes)
}

func TestVertex413SingletonReturnsAPIError(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write([]byte(`{"error":{"code":"invalid_request","message":"request body too large"}}`))
	}))
	t.Cleanup(server.Close)
	model := unitModel()
	model.Name = "gemini-embedding-2"
	client, err := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{BaseURL: server.URL + "/publishers/google/models", API: embedconfig.APIVertex}, Roles: embedconfig.Roles{DocumentFormatter: "titled"}})
	require.NoError(t, err)
	vectors, err := client.EncodeFunc(embedconfig.RoleDocument)(t.Context(), []string{"a"})
	var apiErr *embedclient.APIError
	require.ErrorAs(t, err, &apiErr)
	assert.Equal(t, http.StatusRequestEntityTooLarge, apiErr.StatusCode)
	assert.Equal(t, embedclient.ReasonInvalidRequest, apiErr.Reason)
	assert.False(t, apiErr.InputRejected())
	assert.Nil(t, vectors)
	assert.Equal(t, 1, calls)
}

func TestVertexBatchEmbedContentsCountMismatch(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(t, w, map[string]any{"embeddings": []any{map[string]any{"values": []float64{1, 0}}}})
	}))
	t.Cleanup(server.Close)
	model := unitModel()
	model.Name = "gemini-embedding-2"
	client, err := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{BaseURL: server.URL + "/publishers/google/models", API: embedconfig.APIVertex}, Roles: embedconfig.Roles{QueryPrefix: "query: "}})
	require.NoError(t, err)
	vectors, err := client.EmbedTexts(t.Context(), embedconfig.RoleQuery, []string{"a", "b"})
	require.ErrorContains(t, err, "1 vectors for 2 inputs")
	assert.Nil(t, vectors)
}

func TestVertexGeminiEmbedding2RequiresTaskRoles(t *testing.T) {
	for _, tc := range []struct {
		name  string
		roles embedconfig.Roles
		ok    bool
	}{
		{"no task", embedconfig.Roles{DocumentSuffix: "."}, false},
		{"query prefix", embedconfig.Roles{QueryPrefix: "task: search result | query: "}, true},
		{"document prefix", embedconfig.Roles{DocumentPrefix: "title: none | text: "}, true},
		{"formatter", embedconfig.Roles{DocumentFormatter: "titled"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{"gemini-embedding-2", "gemini-embedding-2-preview"} {
				model := unitModel()
				model.Name = name
				_, err := embedclient.New(embedclient.Options{Model: model, Roles: tc.roles, Deployment: embedconfig.Deployment{BaseURL: "https://aiplatform.googleapis.com/v1/projects/p/locations/global/publishers/google/models", API: embedconfig.APIVertex}})
				if tc.ok {
					assert.NoError(t, err, name)
				} else {
					assert.ErrorContains(t, err, `"task: search result | query: "`, name)
				}
			}
		})
	}
}

func TestGoogleHTTPClientOverridesAPIKey(t *testing.T) {
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"token","token_type":"Bearer","expires_in":3600}`))
	}))
	t.Cleanup(tokenServer.Close)
	path := filepath.Join(t.TempDir(), "credentials.json")
	credentials := fmt.Sprintf(`{"type":"external_account_authorized_user","client_id":"test","client_secret":"test","refresh_token":"test","token_url":%q}`, tokenServer.URL)
	require.NoError(t, os.WriteFile(path, []byte(credentials), 0o600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", path)
	var authorization string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		writeJSON(t, w, map[string]any{"predictions": []any{map[string]any{"embeddings": map[string]any{"values": []float64{1, 0}}}}})
	}))
	t.Cleanup(server.Close)
	httpClient, err := embedclient.GoogleHTTPClient()
	require.NoError(t, err)
	client, err := embedclient.New(embedclient.Options{Model: unitModel(), Deployment: embedconfig.Deployment{BaseURL: server.URL + "/publishers/google/models", API: embedconfig.APIVertex}, HTTP: httpClient, APIKey: "different-key"})
	require.NoError(t, err)
	_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a"})
	require.NoError(t, err)
	assert.Equal(t, "Bearer token", authorization)
}

func TestVertexBatchItemsAndRequests(t *testing.T) {
	for _, tc := range []struct {
		name        string
		model       string
		items       int
		texts       int
		sizes       []int
		rejectAbove int
		message     string
	}{
		{"gemini capped", "gemini-embedding-001", 300, 251, []int{250, 1}, 0, ""},
		{"gemini 2 capped", "gemini-embedding-2", 300, 251, []int{250, 1}, 0, ""},
		{"gemini 2 preview capped", "gemini-embedding-2-preview", 300, 251, []int{250, 1}, 0, ""},
		{"gemini caller cap", "gemini-embedding-001", 3, 4, []int{3, 1}, 0, ""},
		{"text embedding capped", "text-embedding-005", 300, 251, []int{250, 1}, 0, ""},
		{"multilingual capped", "text-multilingual-embedding-002", 300, 251, []int{250, 1}, 0, ""},
		{"other model", "custom-embedding", 300, 2, []int{1, 1}, 0, ""},
		{"split", "gemini-embedding-001", 32, 5, []int{5, 2, 3, 1, 2}, 2, "input token count is 23000 but the model supports up to 20000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sizes []int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := readBody(t, r)
				gemini2 := strings.HasSuffix(r.URL.Path, ":batchEmbedContents")
				items, _ := body["instances"].([]any)
				if gemini2 {
					items, _ = body["requests"].([]any)
				}
				sizes = append(sizes, len(items))
				if tc.rejectAbove > 0 && len(items) > tc.rejectAbove {
					w.WriteHeader(http.StatusBadRequest)
					writeJSON(t, w, map[string]any{"error": map[string]any{"message": tc.message}})
					return
				}
				vectors := make([]any, len(items))
				for i, item := range items {
					var content any
					if gemini2 {
						content = item.(map[string]any)["content"].(map[string]any)["parts"].([]any)[0].(map[string]any)["text"]
					} else {
						content = item.(map[string]any)["content"]
					}
					value, err := strconv.Atoi(content.(string))
					assert.NoError(t, err)
					vectors[i] = map[string]any{"values": []float64{float64(value), 1}}
				}
				if gemini2 {
					writeJSON(t, w, map[string]any{"embeddings": vectors})
					return
				}
				predictions := make([]any, len(vectors))
				for i, vector := range vectors {
					predictions[i] = map[string]any{"embeddings": vector}
				}
				writeJSON(t, w, map[string]any{"predictions": predictions})
			}))
			t.Cleanup(server.Close)
			model := unitModel()
			model.Name = tc.model
			model.Normalization = embedconfig.NormalizationNone
			// The formatter satisfies the Gemini Embedding 2 role check;
			// EncodeFunc sends texts unformatted.
			client, err := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{BaseURL: server.URL + "/publishers/google/models", API: embedconfig.APIVertex}, Roles: embedconfig.Roles{DocumentFormatter: "titled"}, Batch: embedconfig.Batch{Items: tc.items}})
			require.NoError(t, err)
			texts := make([]string, tc.texts)
			for i := range texts {
				texts[i] = strconv.Itoa(i + 1)
			}
			vectors, err := client.EncodeFunc(embedconfig.RoleDocument)(t.Context(), texts)
			require.NoError(t, err)
			require.Len(t, vectors, len(texts))
			assert.Equal(t, tc.sizes, sizes)
			for i, vector := range vectors {
				assert.Equal(t, []float32{float32(i + 1), 1}, vector)
			}
		})
	}
}

func TestVertexInvalidPredictions(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"predictions":[]}`))
	}))
	t.Cleanup(server.Close)
	model := unitModel()
	model.Name = "gemini-embedding-001"
	client, err := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{BaseURL: server.URL + "/publishers/google/models", API: embedconfig.APIVertex}})
	require.NoError(t, err)
	vectors, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a"})
	require.ErrorContains(t, err, "0 vectors for 1 inputs")
	assert.Nil(t, vectors)
}

func TestVertexUsesTransportTimeout(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		select {
		case <-release:
		case <-time.After(time.Second):
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })
	client, err := embedclient.New(embedclient.Options{Model: unitModel(), Deployment: embedconfig.Deployment{BaseURL: server.URL + "/publishers/google/models", API: embedconfig.APIVertex}, Transport: embedconfig.Transport{Timeout: 30 * time.Millisecond}}) //nolint:kennlint // deadlinetest: a real HTTP request must time out
	require.NoError(t, err)
	_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"text"})
	var transportErr *embedclient.TransportError
	require.ErrorAs(t, err, &transportErr)
	assert.True(t, transportErr.Timeout())
}
