package embedserver

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

// The server takes one input per request so each finishes in time under
// SCHED_IDLE; Kit clients split a refused batch on their own.
func TestServeTakesOneInputPerRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, record, _ := startServe(t, ctx, t.TempDir(), new(fakeEngine), daemon.Endpoint.ListenContext)
	base := record.Endpoint().BaseURL() + "/v1"
	for _, route := range []struct{ path, one, two string }{
		{"/embed", `{"model":"nomic-embed-text","dimensions":8,"inputs":[{"role":"document","text":"a"}]}`, `{"model":"nomic-embed-text","dimensions":8,"inputs":[{"role":"document","text":"a"},{"role":"document","text":"b"}]}`},
		{"/embeddings", `{"model":"nomic-embed-text","input":["a"]}`, `{"model":"nomic-embed-text","input":["a","b"]}`},
	} {
		t.Run(route.path, func(t *testing.T) {
			for body, want := range map[string]int{route.one: http.StatusOK, route.two: http.StatusRequestEntityTooLarge} {
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+route.path, strings.NewReader(body))
				require.NoError(t, err)
				req.Header.Set("Content-Type", "application/json")
				res, err := http.DefaultClient.Do(req)
				require.NoError(t, err)
				res.Body.Close()
				assert.Equal(t, want, res.StatusCode, body)
			}
		})
	}
}

// Clients keep every vector, in order, when the server refuses a batch.
func TestServeLimitDoesNotChangeClientResults(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, record, _ := startServe(t, ctx, t.TempDir(), new(fakeEngine), daemon.Endpoint.ListenContext)
	for _, api := range []embedconfig.API{embedconfig.APIKit, embedconfig.APIOpenAI} {
		client, err := embedclient.New(embedclient.Options{
			Model:      embedconfig.Model{Name: "nomic-embed-text", Dimensions: 8, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone, RequestDimensions: true},
			Roles:      embedconfig.Roles{QueryFormatter: "as-given"},
			Deployment: embedconfig.Deployment{API: api, BaseURL: record.Endpoint().BaseURL() + "/v1"},
		})
		require.NoError(t, err)
		texts := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
		vectors, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, texts)
		require.NoError(t, err, api)
		assert.Len(t, vectors, len(texts), api)
	}
}
