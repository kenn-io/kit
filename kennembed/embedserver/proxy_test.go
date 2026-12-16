package embedserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/embedmodel"
)

func proxyDescriptor() embedmodel.Descriptor {
	return embedmodel.Descriptor{Model: embedconfig.Model{Name: "example", Dimensions: 2, Metric: embedconfig.MetricCosine, Normalization: embedconfig.NormalizationNone}}
}

type proxyBackend struct{ calls, dims int }

func (b *proxyBackend) Encode(ctx context.Context, dims int, inputs []embedclient.Input) ([][]float32, error) {
	b.calls++
	b.dims = dims
	return (testBackend{}).Encode(ctx, dims, inputs)
}

type countingLimiter struct{ calls, limit int }

func (l *countingLimiter) Allow() bool { l.calls++; return l.calls <= l.limit }

func TestProxyAdmission(t *testing.T) {
	const query = `{"model":"example","inputs":[{"role":"query","text":"hello"}]}`
	for _, tc := range []struct {
		name, path, body, code, wantMessage string
		principal                           Principal
		authErr                             error
		status                              int
	}{
		{"auth", "/embed", query, "unauthorized", "", Principal{}, errors.New("secret hook error"), 401},
		{"model", "/embed", strings.Replace(query, "example", "other", 1), "model_not_found", "", Principal{}, nil, 404},
		{"dimensions", "/embed", strings.Replace(query, `"inputs"`, `"dimensions":3,"inputs"`, 1), "invalid_request", "", Principal{}, nil, 400},
		{"document", "/embed", strings.Replace(query, "query", "document", 1), "forbidden", "", Principal{}, nil, 403},
		{"malformed document", "/embed", `{"model":"example","inputs":[{"role":"document"}]}`, "invalid_request", "", Principal{}, nil, 400},
		{"model before invalid input", "/embed", `{"model":"other","inputs":[{"role":"document"}]}`, "model_not_found", "", Principal{}, nil, 404},
		{"dimensions before invalid input", "/embed", `{"model":"example","dimensions":3,"inputs":[{"role":"document"}]}`, "invalid_request", "invalid dimensions", Principal{}, nil, 400},
		{"role before count", "/embed", `{"model":"example","inputs":[{"role":"document","text":"a"},{"role":"query","text":"b"}]}`, "forbidden", "", Principal{MaxInputs: 1}, nil, 403},
		{"role after count", "/embed", `{"model":"example","inputs":[{"role":"query","text":"a"},{"role":"document","text":"b"}]}`, "forbidden", "", Principal{MaxInputs: 1}, nil, 403},
		{"openai role", "/embeddings", `{"model":"example","input":"hello"}`, "forbidden", "", Principal{}, nil, 403},
		{"rate", "/embed", query, "rate_limited", "", Principal{Requests: &countingLimiter{}}, nil, 429},
		{"inputs", "/embed", `{"model":"example","inputs":[{"role":"query","text":"a"},{"role":"query","text":"b"}]}`, "input_too_long", "", Principal{MaxInputs: 1}, nil, 413},
		{"inputs stops before tail validation", "/embed", `{"model":"example","inputs":[{"role":"query","text":"a"},{"role":"query","text":"b"},{"role":"bad"}]}`, "input_too_long", "", Principal{MaxInputs: 1}, nil, 413},
		{"bytes", "/embed", query, "input_too_long", "", Principal{MaxBytes: 10}, nil, 413},
		{"negative", "/embed", query, "internal_error", "", Principal{MaxInputs: -1}, nil, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &proxyBackend{}
			limiter := &countingLimiter{limit: 1}
			if tc.principal.Requests == nil {
				tc.principal.Requests = limiter
			}
			h, err := Proxy(b, ProxyOptions{Descriptor: proxyDescriptor(), Authorize: func(*http.Request) (Principal, error) { return tc.principal, tc.authErr }})
			require.NoError(t, err)
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.ContentLength = -1
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			assert.Equal(t, tc.status, w.Code)
			assert.Contains(t, w.Body.String(), tc.code)
			assert.NotContains(t, w.Body.String(), "secret hook error")
			assert.Zero(t, b.calls)
			assert.Zero(t, limiter.calls)
			if tc.wantMessage != "" {
				assert.Contains(t, w.Body.String(), tc.wantMessage)
			}
		})
	}
	for _, tc := range []struct {
		name      string
		principal Principal
	}{
		{"allowing limiter", Principal{Requests: &countingLimiter{limit: 1}}},
		{"exact input limit", Principal{MaxInputs: 1}},
		{"exact byte limit", Principal{MaxBytes: int64(len(query))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &proxyBackend{}
			h, err := Proxy(b, ProxyOptions{Descriptor: proxyDescriptor(), Authorize: func(*http.Request) (Principal, error) { return tc.principal, nil }})
			require.NoError(t, err)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/embed", strings.NewReader(query)))
			assert.Equal(t, 200, w.Code)
			assert.Equal(t, 1, b.calls)
			assert.Equal(t, 2, b.dims)
			if limiter, ok := tc.principal.Requests.(*countingLimiter); ok {
				assert.Equal(t, 1, limiter.calls)
			}
		})
	}
	for _, tc := range []struct {
		method, path string
		status       int
	}{
		{http.MethodGet, "/embed", 405},
		{http.MethodPost, "/other", 404},
	} {
		t.Run(tc.method+tc.path, func(t *testing.T) {
			authCalled := false
			h, err := Proxy(testBackend{}, ProxyOptions{Descriptor: proxyDescriptor(), Authorize: func(*http.Request) (Principal, error) { authCalled = true; return Principal{}, errors.New("denied") }})
			require.NoError(t, err)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, nil))
			assert.Equal(t, tc.status, w.Code)
			assert.False(t, authCalled)
			if tc.status == 405 {
				assert.Equal(t, "POST", w.Header().Get("Allow"))
			}
		})
	}
}

func TestProxyConstructor(t *testing.T) {
	auth := func(*http.Request) (Principal, error) { return Principal{}, nil }
	for _, tc := range []struct {
		name    string
		backend embedclient.Backend
		opts    ProxyOptions
		message string
	}{
		{"nil backend", nil, ProxyOptions{Descriptor: proxyDescriptor(), Authorize: auth}, "nil backend"},
		{"nil authorize", testBackend{}, ProxyOptions{Descriptor: proxyDescriptor()}, "nil authorize hook"},
		{"invalid descriptor", testBackend{}, ProxyOptions{Authorize: auth}, "embed model name is required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Proxy(tc.backend, tc.opts)
			assert.ErrorContains(t, err, tc.message)
		})
	}
}

func TestProxyEndToEnd(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer provider-key", r.Header.Get("Authorization"))
		var req struct {
			Input []string `json:"input"`
		}
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		data := make([]map[string]any, len(req.Input))
		for i := range data {
			data[i] = map[string]any{"index": i, "embedding": []float32{0.6, 0.8}}
		}
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": data}))
	}))
	t.Cleanup(provider.Close)
	model := proxyDescriptor().Model
	upstream, err := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{API: embedconfig.APIOpenAI, BaseURL: provider.URL, TrustPrivateNetwork: true}, APIKey: "provider-key"})
	require.NoError(t, err)
	h, err := Proxy(upstream, ProxyOptions{Descriptor: proxyDescriptor(), AllowDocuments: true, Authorize: func(r *http.Request) (Principal, error) {
		if r.Header.Get("Authorization") != "Bearer device-token" {
			return Principal{}, errors.New("bad token")
		}
		return Principal{MaxInputs: 2}, nil
	}})
	require.NoError(t, err)
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	client, err := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: server.URL, TrustPrivateNetwork: true}, APIKey: "device-token"})
	require.NoError(t, err)
	inputs := []embedclient.Input{{Role: embedconfig.RoleQuery, Text: "a"}, {Role: embedconfig.RoleQuery, Text: "b"}, {Role: embedconfig.RoleQuery, Text: "c"}, {Role: embedconfig.RoleQuery, Text: "d"}}
	vectors, err := client.Encode(t.Context(), 2, inputs)
	require.NoError(t, err)
	assert.Len(t, vectors, 4)
	assert.Empty(t, embedclient.Check(t.Context(), embedclient.CheckOptions{BaseURL: server.URL, Model: "example", Dimensions: 2, APIKey: "device-token"}))
	for _, tc := range []struct {
		name   string
		token  string
		allow  bool
		status int
	}{{"unauthorized", "wrong", true, http.StatusUnauthorized}, {"forbidden", "device-token", false, http.StatusForbidden}} {
		t.Run(tc.name, func(t *testing.T) {
			handler, err := Proxy(testBackend{}, ProxyOptions{Descriptor: proxyDescriptor(), AllowDocuments: tc.allow, Authorize: func(r *http.Request) (Principal, error) {
				if r.Header.Get("Authorization") != "Bearer device-token" {
					return Principal{}, errors.New("denied")
				}
				return Principal{}, nil
			}})
			require.NoError(t, err)
			s := httptest.NewServer(handler)
			t.Cleanup(s.Close)
			c, e := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: s.URL, TrustPrivateNetwork: true}, APIKey: tc.token})
			require.NoError(t, e)
			_, e = c.Encode(t.Context(), 2, []embedclient.Input{{Role: embedconfig.RoleDocument, Text: "a"}})
			var api *embedclient.APIError
			require.ErrorAs(t, e, &api)
			assert.Equal(t, tc.status, api.StatusCode)
			assert.True(t, api.CredentialsRejected())
		})
	}
}

func TestProxySplitDoesNotChargeRefusedBatch(t *testing.T) {
	limiter := &countingLimiter{limit: 2}
	backend := &proxyBackend{}
	h, err := Proxy(backend, ProxyOptions{Descriptor: proxyDescriptor(), Authorize: func(*http.Request) (Principal, error) {
		return Principal{MaxInputs: 2, Requests: limiter}, nil
	}})
	require.NoError(t, err)
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	client, err := embedclient.New(embedclient.Options{Model: proxyDescriptor().Model, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: server.URL, TrustPrivateNetwork: true}})
	require.NoError(t, err)
	inputs := []embedclient.Input{{Role: embedconfig.RoleQuery, Text: "a"}, {Role: embedconfig.RoleQuery, Text: "b"}, {Role: embedconfig.RoleQuery, Text: "c"}, {Role: embedconfig.RoleQuery, Text: "d"}}
	vectors, err := client.Encode(t.Context(), 2, inputs)
	require.NoError(t, err)
	assert.Len(t, vectors, 4)
	assert.Equal(t, 2, limiter.calls, "only the two admitted halves are charged")
	assert.Equal(t, 2, backend.calls, "the client retries as two batches")
}
