package vector_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/vector"
)

func TestFillClientPartialInvalidVector(t *testing.T) {
	for _, allBad := range []bool{false, true} {
		t.Run(fmt.Sprintf("all_bad_%v", allBad), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var request struct {
					Input []string `json:"input"`
				}
				if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
					http.Error(w, err.Error(), 400)
					return
				}
				data := make([]map[string]any, len(request.Input))
				for i, text := range request.Input {
					v := []float32{1, 0}
					if allBad || text == "bad" {
						v = []float32{0, 0}
					}
					data[i] = map[string]any{"index": i, "embedding": v}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
			}))
			t.Cleanup(server.Close)
			client, err := embedclient.New(embedclient.Options{Model: embedconfig.Model{Name: "m", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}, Deployment: embedconfig.Deployment{BaseURL: server.URL}})
			require.NoError(t, err)
			store := newMemStore()
			store.content = map[int64]string{1: "good", 2: "bad", 3: "later"}
			stats, err := vector.Fill(t.Context(), store, 7, client.EncodeFunc(embedconfig.RoleDocument), vector.WithFillScanBatch[int64](3), vector.WithFillBatch[int64](vector.WithBatchSize(3)), vector.WithFillEncodeError[int64](func(_ int64, err error) bool {
				var api *embedclient.APIError
				return errors.As(err, &api) && api.InputRejected()
			}))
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
