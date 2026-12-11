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
	"go.kenn.io/kit/embedlocal"
)

// kennembed asks Kit clients for one input per request but serves any size.
func TestServeAdvertisesOneInputAndAcceptsMore(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, record, _ := startServe(t, ctx, t.TempDir(), new(fakeEngine), daemon.Endpoint.ListenContext)
	base := record.Endpoint().BaseURL() + "/v1"
	for _, route := range []struct{ path, body string }{
		{"/embed", `{"model":"nomic-embed-text","dimensions":8,"inputs":[{"role":"document","text":"a"},{"role":"document","text":"b"}]}`},
		{"/embeddings", `{"model":"nomic-embed-text","input":["a","b"]}`},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, base+route.path, strings.NewReader(route.body))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		res.Body.Close()
		assert.Equal(t, http.StatusOK, res.StatusCode, route.path)
		assert.Equal(t, "1", res.Header.Get(embedclient.BatchItemsHeader), route.path)
	}
}

// The client matches the name kennembed answers its ping with.
func TestPingServiceMatchesTheClient(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	engine := new(fakeEngine)
	_, record, _ := startServe(t, ctx, t.TempDir(), engine, daemon.Endpoint.ListenContext)
	info, err := daemon.ProbeHTTP(t.Context(), http.DefaultClient, record.Endpoint().BaseURL(), daemon.ProbeOptions{ExpectedService: "kit-embed"})
	require.NoError(t, err)
	assert.Equal(t, embedlocal.Service, info.Service)
	for _, api := range []embedconfig.API{embedconfig.APIKit, embedconfig.APIOpenAI} {
		client, err := embedclient.New(embedclient.Options{
			Model:      embedconfig.Model{Name: "nomic-embed-text", Dimensions: 8, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone, RequestDimensions: true},
			Roles:      embedconfig.Roles{QueryFormatter: "as-given"},
			Deployment: embedconfig.Deployment{API: api, BaseURL: record.Endpoint().BaseURL() + "/v1"},
			Batch:      embedconfig.Batch{Items: embedlocal.BatchItems},
		})
		require.NoError(t, err)
		vectors, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b", "c"})
		require.NoError(t, err, api)
		assert.Len(t, vectors, 3, api)
	}
}
