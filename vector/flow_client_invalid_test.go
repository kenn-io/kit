package vector_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/vector"
)

// zeroVectorClient returns a client whose endpoint answers with a zero vector
// for each text bad selects by its value and request size.
func zeroVectorClient(t *testing.T, roles embedconfig.Roles, bad func(text string, n int) bool) *embedclient.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []string `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		data := make([]map[string]any, len(request.Input))
		for i, text := range request.Input {
			v := []float32{1, 0}
			if bad(text, len(request.Input)) {
				v = []float32{0, 0}
			}
			data[i] = map[string]any{"index": i, "embedding": v}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(server.Close)
	client, err := embedclient.New(embedclient.Options{Model: embedconfig.Model{Name: "m", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}, Roles: roles, Deployment: embedconfig.Deployment{BaseURL: server.URL}})
	require.NoError(t, err)
	return client
}

// skipAPIRefusal matches endpoint refusals the way AgentsView, Kata, and Forge do.
func skipAPIRefusal(_ int64, err error) bool {
	api, ok := errors.AsType[*embedclient.APIError](err)
	return ok && api.InputRejected()
}

func TestFillClientPartialInvalidVector(t *testing.T) {
	for _, allBad := range []bool{false, true} {
		t.Run(fmt.Sprintf("all_bad_%v", allBad), func(t *testing.T) {
			client := zeroVectorClient(t, embedconfig.Roles{}, func(text string, _ int) bool { return allBad || text == "bad" })
			store := newMemStore()
			store.content = map[int64]string{1: "good", 2: "bad", 3: "later"}
			stats, err := vector.Fill(t.Context(), store, 7, client.EncodeFunc(embedconfig.RoleDocument), vector.WithFillScanBatch[int64](3), vector.WithFillBatch[int64](vector.WithBatchSize(3)), vector.WithFillEncodeError[int64](skipAPIRefusal))
			if allBad {
				require.Error(t, err)
				assert.Zero(t, stats.Documents)
				assert.Zero(t, stats.Skipped)
			} else {
				require.NoError(t, err)
				assert.Equal(t, 2, stats.Documents)
				assert.Equal(t, 1, stats.Skipped)
			}
		})
	}
}

func TestFillClientPartialInvalidThroughReuse(t *testing.T) {
	client := zeroVectorClient(t, embedconfig.Roles{DocumentPrefix: "doc: "}, func(text string, _ int) bool { return strings.Contains(text, "bad") })
	cache := map[string][]float32{"cached": {1, 0}}
	enc := func(ctx context.Context, texts []string) ([][]float32, error) {
		var missing []string
		seen := map[string]bool{}
		for _, text := range texts {
			if _, ok := cache[text]; !ok && !seen[text] {
				missing = append(missing, text)
				seen[text] = true
			}
		}
		if len(missing) > 0 {
			got, err := client.EmbedTexts(ctx, embedconfig.RoleDocument, missing)
			if err != nil {
				return nil, err
			}
			for i, text := range missing {
				cache[text] = got[i]
			}
		}
		out := make([][]float32, len(texts))
		for i, text := range texts {
			out[i] = cache[text]
		}
		return out, nil
	}
	store := newMemStore()
	store.content = map[int64]string{1: "cached", 2: "bad", 3: "bad", 4: "good", 5: "good"}
	stats, err := vector.Fill(t.Context(), store, 7, enc, vector.WithFillScanBatch[int64](5), vector.WithFillBatch[int64](vector.WithBatchSize(5)), vector.WithFillEncodeError[int64](skipAPIRefusal))
	require.NoError(t, err)
	assert.Equal(t, 3, stats.Documents)
	assert.Equal(t, 2, stats.Skipped)
}

func TestFillClientPartialInvalidOriginalResponseHasNoOtherValidDocument(t *testing.T) {
	client := zeroVectorClient(t, embedconfig.Roles{}, func(text string, n int) bool { return text == "b" || (text == "c" && n > 1) })
	store := newMemStore()
	store.content = map[int64]string{1: "first", 2: "second"}
	stats, err := vector.Fill(t.Context(), store, 7, client.EncodeFunc(embedconfig.RoleDocument), vector.WithFillScanBatch[int64](2), vector.WithFillBatch[int64](vector.WithBatchSize(3)), vector.WithFillPrepared[int64](func(_ context.Context, p vector.Pending[int64]) ([]vector.PreparedChunk, error) {
		if p.Doc == 1 {
			return []vector.PreparedChunk{{Text: "a"}, {Index: 1, Text: "b"}}, nil
		}
		return []vector.PreparedChunk{{Text: "c"}}, nil
	}), vector.WithFillEncodeError[int64](skipAPIRefusal))
	require.Error(t, err)
	assert.Zero(t, stats.Skipped)
}
