package embedlocal_test

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	jsonv2 "encoding/json/v2"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedlocal"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// When other work keeps every core busy, one input can take well over two
// minutes, and the server replies only after the last input in a request.
func TestDefaultRequestsFinishInTimeOnABusyMachine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const perInput = 145 * time.Second
		requests := 0
		server := roundTrip(func(r *http.Request) (*http.Response, error) {
			requests++
			var body struct {
				Input []string `json:"input"`
			}
			if err := jsonv2.UnmarshalRead(r.Body, &body); err != nil {
				return nil, err
			}
			select {
			case <-time.After(time.Duration(len(body.Input)) * perInput):
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			data := make([]map[string]any, len(body.Input))
			for i := range data {
				data[i] = map[string]any{"index": i, "embedding": []float32{1, 0}}
			}
			reply, err := jsonv2.Marshal(map[string]any{"data": data})
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(reply)))}, err
		})
		client, err := embedclient.New(embedclient.Options{
			Model:      embedconfig.Model{Name: "test", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone},
			Deployment: embedconfig.Deployment{BaseURL: "http://127.0.0.1:1/v1"},
			Batch:      embedconfig.Batch{Items: embedlocal.BatchItems},
			HTTP:       &http.Client{Transport: server, Timeout: embedlocal.RequestTimeout},
		})
		require.NoError(t, err)

		texts := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
		vectors, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, texts)

		require.NoError(t, err)
		assert.Len(t, vectors, len(texts))
		assert.Equal(t, len(texts), requests, "a timed-out request is split and its work redone")
	})
}
