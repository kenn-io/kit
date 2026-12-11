package embedclient

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/vector"
)

type lookupRoundTripFunc func(*http.Request) (*http.Response, error)

func (f lookupRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLookupTimeoutSplitting(t *testing.T) {
	for _, tc := range []struct {
		name       string
		texts      []string
		failSingle bool
		cancel     bool
		wantCalls  int
	}{
		{name: "split and embed miss", texts: []string{"a", "b"}, wantCalls: 4},
		{name: "single timeout", texts: []string{"a"}, failSingle: true, wantCalls: 2},
		{name: "failed split does not send text", texts: []string{"a", "b"}, failSingle: true, wantCalls: 4},
		{name: "caller canceled", texts: []string{"a", "b"}, cancel: true, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls, embeds := 0, 0
			transport := lookupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Path != "/lookup" {
					embeds++
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":[{"index":0,"embedding":[1,2]}]}`)), Header: make(http.Header)}, nil
				}
				var body struct {
					Inputs []LookupInput `json:"inputs"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					return nil, fmt.Errorf("invalid request: %w", err)
				}
				if tc.cancel {
					cancel()
					return nil, context.Canceled
				}
				if len(body.Inputs) > 1 || (tc.failSingle && body.Inputs[0].SHA256 == fmt.Sprintf("%x", sha256.Sum256([]byte(tc.texts[len(tc.texts)-1])))) {
					return nil, context.DeadlineExceeded
				}
				response := `{"data":[],"missing":[0]}`
				if body.Inputs[0].SHA256 == fmt.Sprintf("%x", sha256.Sum256([]byte("b"))) {
					response = `{"data":[{"index":0,"embedding":[3,4]}],"missing":[]}`
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(response)), Header: make(http.Header)}, nil
			})
			c, err := New(Options{Model: embedconfig.Model{Name: "example", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: "http://embed.test", TrustPrivateNetwork: true}, HTTP: &http.Client{Transport: transport}, Retry: Retry{MaxAttempts: 2, InitialBackoff: 1}})
			require.NoError(t, err)
			enc, err := c.LookupEncodeFunc(embedconfig.RoleDocument, "")
			require.NoError(t, err)
			got, err := enc(ctx, tc.texts)
			if tc.failSingle || tc.cancel {
				require.Error(t, err)
				assert.Zero(t, embeds)
				if tc.failSingle {
					require.ErrorIs(t, err, context.DeadlineExceeded)
				} else {
					require.ErrorIs(t, err, context.Canceled)
				}
			} else {
				require.NoError(t, err)
				assert.Equal(t, [][]float32{{1, 2}, {3, 4}}, got)
				assert.Equal(t, 1, embeds)
			}
			assert.Equal(t, tc.wantCalls, calls)
		})
	}
}

func TestLookupEncodeFunc(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			http.NotFound(w, r)
			return
		}
		calls++
		if r.URL.Path == "/lookup" {
			var req struct {
				VectorSpace string `json:"vector_space"`
				Inputs      []struct {
					SHA256 string `json:"sha256"`
				} `json:"inputs"`
			}
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) || !assert.Len(t, req.Inputs, 2) {
				return
			}
			assert.Equal(t, "space", req.VectorSpace)
			assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte("prefix: a"))), req.Inputs[0].SHA256)
			_, _ = w.Write([]byte(`{"data":[{"index":1,"embedding":[3,4]}],"missing":[0]}`))
			return
		}
		var req struct {
			Inputs []Input `json:"inputs"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req)) || !assert.Len(t, req.Inputs, 1) {
			return
		}
		assert.Equal(t, "prefix: a", req.Inputs[0].Text)
		_, _ = w.Write([]byte(`{"data":[{"index":0,"embedding":[1,2]}]}`))
	}))
	t.Cleanup(server.Close)
	c, err := New(Options{Model: embedconfig.Model{Name: "example", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: server.URL, TrustPrivateNetwork: true}})
	require.NoError(t, err)
	enc, err := c.LookupEncodeFunc(embedconfig.RoleDocument, "space")
	require.NoError(t, err)
	got, err := enc(t.Context(), []string{"prefix: a", "b"})
	require.NoError(t, err)
	assert.Equal(t, [][]float32{{1, 2}, {3, 4}}, got)
	_, err = enc(t.Context(), []string{" "})
	require.ErrorIs(t, err, vector.ErrEmptyEmbeddingInput)
	assert.Equal(t, 2, calls)
}

func TestLookupRejectsBadResponses(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"duplicate index", `{"data":[{"index":0,"embedding":[1,2]}],"missing":[0]}`, "duplicate index 0"},
		{"out of range index", `{"data":[],"missing":[2,0]}`, "invalid missing index"},
		{"count mismatch", `{"data":[],"missing":[0]}`, "contained 0 vectors for 2 inputs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(tc.body)) }))
			t.Cleanup(server.Close)
			c, err := New(Options{Model: embedconfig.Model{Name: "example", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: server.URL, TrustPrivateNetwork: true}})
			require.NoError(t, err)
			enc, err := c.LookupEncodeFunc(embedconfig.RoleQuery, "")
			require.NoError(t, err)
			_, err = enc(t.Context(), []string{"a", "b"})
			assert.ErrorContains(t, err, tc.want)
		})
	}
}

func TestLookupUnavailable(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; http.NotFound(w, r) }))
	t.Cleanup(server.Close)
	model := embedconfig.Model{Name: "example", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}
	c, err := New(Options{Model: model, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: server.URL, TrustPrivateNetwork: true}})
	require.NoError(t, err)
	enc, err := c.LookupEncodeFunc(embedconfig.RoleQuery, "")
	require.NoError(t, err)
	_, err = enc(t.Context(), []string{"a"})
	var api *APIError
	require.ErrorAs(t, err, &api)
	assert.Equal(t, 404, api.StatusCode)
	assert.Equal(t, 1, calls)
}

func TestLookupNonKit(t *testing.T) {
	model := embedconfig.Model{Name: "example", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}
	c, err := New(Options{Model: model, Deployment: embedconfig.Deployment{API: embedconfig.APIOpenAI, BaseURL: "http://localhost", TrustPrivateNetwork: true}})
	require.NoError(t, err)
	_, err = c.LookupEncodeFunc(embedconfig.RoleQuery, "")
	require.ErrorContains(t, err, "lookup requires kit API")
	kitClient, err := New(Options{Model: model, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: "http://localhost", TrustPrivateNetwork: true}})
	require.NoError(t, err)
	_, err = kitClient.LookupEncodeFunc(embedconfig.Role("invalid"), "")
	require.ErrorContains(t, err, "embed role must be document or query")
}

func TestLookupSingleInputTooLarge(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusRequestEntityTooLarge) }))
	t.Cleanup(server.Close)
	c, err := New(Options{Model: embedconfig.Model{Name: "example", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: server.URL, TrustPrivateNetwork: true}})
	require.NoError(t, err)
	enc, err := c.LookupEncodeFunc(embedconfig.RoleQuery, "")
	require.NoError(t, err)
	_, err = enc(t.Context(), []string{"one"})
	var api *APIError
	require.ErrorAs(t, err, &api)
	assert.Equal(t, http.StatusRequestEntityTooLarge, api.StatusCode)
}

func TestLookupBatchLimitSplitting(t *testing.T) {
	bHash := fmt.Sprintf("%x", sha256.Sum256([]byte("b")))
	for _, tc := range []struct {
		name            string
		texts           []string
		status          int
		body            string
		refuseSingle    bool
		cancel          bool
		wantErr         bool
		wantLookupCalls int
		wantEmbedCalls  int
	}{
		{
			name:            "400 batch limit splits",
			texts:           []string{"a", "b"},
			status:          http.StatusBadRequest,
			body:            `{"error":{"message":"maximum inputs per request is 1"}}`,
			wantLookupCalls: 3,
			wantEmbedCalls:  1,
		},
		{
			name:            "422 batch limit splits",
			texts:           []string{"a", "b"},
			status:          http.StatusUnprocessableEntity,
			body:            `{"error":{"message":"batch size limit is 1"}}`,
			wantLookupCalls: 3,
			wantEmbedCalls:  1,
		},
		{
			name:            "unrecognized 400 does not split",
			texts:           []string{"a", "b"},
			status:          http.StatusBadRequest,
			body:            `{"error":{"message":"bad query"}}`,
			wantErr:         true,
			wantLookupCalls: 1,
		},
		{
			name:            "single input batch limit returns APIError",
			texts:           []string{"a"},
			status:          http.StatusBadRequest,
			body:            `{"error":{"message":"maximum inputs per request is 1"}}`,
			refuseSingle:    true,
			wantErr:         true,
			wantLookupCalls: 1,
		},
		{
			name:            "canceled caller does not split",
			texts:           []string{"a", "b"},
			status:          http.StatusBadRequest,
			body:            `{"error":{"message":"maximum inputs per request is 1"}}`,
			cancel:          true,
			wantErr:         true,
			wantLookupCalls: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			lookupCalls, embedCalls := 0, 0
			transport := lookupRoundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/lookup" {
					embedCalls++
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(strings.NewReader(`{"data":[{"index":0,"embedding":[1,2]}]}`)),
						Header:     make(http.Header),
					}, nil
				}
				lookupCalls++
				var req struct {
					Inputs []LookupInput `json:"inputs"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					return nil, fmt.Errorf("invalid request: %w", err)
				}
				if tc.cancel {
					cancel()
					return &http.Response{
						StatusCode: tc.status,
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Header:     make(http.Header),
					}, nil
				}
				if len(req.Inputs) > 1 || tc.refuseSingle {
					return &http.Response{
						StatusCode: tc.status,
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Header:     make(http.Header),
					}, nil
				}
				response := `{"data":[],"missing":[0]}`
				if req.Inputs[0].SHA256 == bHash {
					response = `{"data":[{"index":0,"embedding":[3,4]}],"missing":[]}`
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(response)),
					Header:     make(http.Header),
				}, nil
			})
			c, err := New(Options{
				Model:      embedconfig.Model{Name: "example", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone},
				Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: "http://embed.test", TrustPrivateNetwork: true},
				HTTP:       &http.Client{Transport: transport},
			})
			require.NoError(t, err)
			enc, err := c.LookupEncodeFunc(embedconfig.RoleDocument, "")
			require.NoError(t, err)
			got, err := enc(ctx, tc.texts)
			if tc.wantErr {
				var api *APIError
				require.ErrorAs(t, err, &api)
				assert.Equal(t, tc.status, api.StatusCode)
				_, wrapped := errors.AsType[*requestLimitError](err)
				assert.False(t, wrapped)
			} else {
				require.NoError(t, err)
				assert.Equal(t, [][]float32{{1, 2}, {3, 4}}, got)
			}
			assert.Equal(t, tc.wantLookupCalls, lookupCalls)
			assert.Equal(t, tc.wantEmbedCalls, embedCalls)
		})
	}
}
