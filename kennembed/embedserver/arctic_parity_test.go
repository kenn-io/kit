package embedserver

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/internal/embedassets"
	"go.kenn.io/kit/internal/embedtest"
)

func TestNativeArcticAndNomicParity(t *testing.T) {
	dir, library := os.Getenv("KIT_EMBED_TEST_DIR"), os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if dir == "" || library == "" {
		t.Skip("native parity assets are unset")
	}
	for _, order := range [][]string{{embedassets.TextModel, embedassets.ArcticXSModel}, {embedassets.ArcticXSModel, embedassets.TextModel}} {
		t.Run(order[0], func(t *testing.T) {
			m, err := openModels(dir, library, nil)
			require.NoError(t, err)
			m.env.resolveHF = stagedNomicResolver(dir)
			require.NotNil(t, m.env.resolveHF, "stage the Nomic model for offline parity")
			ctx, cancel := context.WithCancel(t.Context())
			rec, done := startServeWithModels(t, ctx, m, nil)
			defer func() { cancel(); require.NoError(t, <-done) }()
			for _, name := range order {
				fixture := "testdata/ollama.json"
				if name == embedassets.ArcticXSModel {
					fixture = "testdata/arctic-xs.json"
				}
				for _, sample := range embedtest.Load(t, fixture) {
					for _, route := range []string{"/v1/embeddings", "/v1/embed"} {
						body := map[string]any{"model": name, "input": sample.Input}
						if route == "/v1/embed" {
							body = map[string]any{"model": name, "inputs": []map[string]string{{"role": "document", "text": sample.Input}}}
						}
						encoded, err := json.Marshal(body)
						require.NoError(t, err)
						req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, rec.Endpoint().BaseURL()+route, strings.NewReader(string(encoded)))
						require.NoError(t, err)
						resp, err := http.DefaultClient.Do(req)
						require.NoError(t, err)
						var got struct {
							Data []struct {
								Embedding []float32 `json:"embedding"`
							} `json:"data"`
							Usage struct {
								Prompt int `json:"prompt_tokens"`
							} `json:"usage"`
						}
						require.Equal(t, http.StatusOK, resp.StatusCode)
						require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
						require.NoError(t, resp.Body.Close())
						require.Len(t, got.Data, 1)
						if route == "/v1/embeddings" {
							assert.Equal(t, sample.Tokens, got.Usage.Prompt)
						}
						sample.AssertParity(t, got.Data[0].Embedding)
					}
				}
			}
		})
	}
}
