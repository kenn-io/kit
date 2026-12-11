package embedserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

// kennembed asks Kit clients for one input per request.
func TestServeAdvertisesOneInput(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, record, _ := startServe(t, ctx, t.TempDir(), new(fakeEngine), daemon.Endpoint.ListenContext)
	base := record.Endpoint().BaseURL() + "/v1"
	for _, route := range []struct{ path, body string }{
		{"/embed", `{"model":"nomic-embed-text","dimensions":8,"inputs":[{"role":"document","text":"a"}]}`},
		{"/embeddings", `{"model":"nomic-embed-text","input":["a"]}`},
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

// inputCounter records how many inputs each embeddings request carries.
type inputCounter struct {
	mu    sync.Mutex
	sizes []int
}

func (c *inputCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "/embeddings") {
		body, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		var parsed struct {
			Input []any `json:"input"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.sizes = append(c.sizes, len(parsed.Input))
		c.mu.Unlock()
	}
	return http.DefaultTransport.RoundTrip(req)
}

// A client configured for batches of eight recognizes a running kennembed by
// its ping and sends one input per request from the first one.
func TestClientIdentifiesKennembedAndSendsOneInputPerRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, record, _ := startServe(t, ctx, t.TempDir(), new(fakeEngine), daemon.Endpoint.ListenContext)
	counter := new(inputCounter)
	client, err := embedclient.New(embedclient.Options{
		Model:      embedconfig.Model{Name: "nomic-embed-text", Dimensions: 768, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone},
		Deployment: embedconfig.Deployment{BaseURL: record.Endpoint().BaseURL() + "/v1"},
		Batch:      embedconfig.Batch{Items: 8},
		HTTP:       &http.Client{Transport: counter},
	})
	require.NoError(t, err)
	_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
	require.NoError(t, err)
	assert.Equal(t, []int{1, 1}, counter.sizes)
}
