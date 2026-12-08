package embedserver

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

type denyLimiter struct{}

func (denyLimiter) Allow() bool { return false }

type unreadBody struct{ read bool }

func (b *unreadBody) Read([]byte) (int, error) { b.read = true; return 0, io.EOF }
func (*unreadBody) Close() error               { return nil }

func TestProxyAdmission(t *testing.T) {
	const query = `{"model":"example","inputs":[{"role":"query","text":"hello"}]}`
	for _, tc := range []struct {
		name, path, body, code string
		principal              Principal
		authErr                error
		status                 int
	}{
		{"auth", "/embed", query, "unauthorized", Principal{}, errors.New("secret hook error"), 401},
		{"blank", "/embed", query, "unauthorized", Principal{ID: " "}, nil, 401},
		{"model", "/embed", strings.Replace(query, "example", "other", 1), "model_not_found", Principal{ID: "x"}, nil, 404},
		{"dimensions", "/embed", strings.Replace(query, `"inputs"`, `"dimensions":3,"inputs"`, 1), "invalid_request", Principal{ID: "x"}, nil, 400},
		{"document", "/embed", strings.Replace(query, "query", "document", 1), "forbidden", Principal{ID: "x"}, nil, 403},
		{"openai role", "/embeddings", `{"model":"example","input":"hello"}`, "forbidden", Principal{ID: "x"}, nil, 403},
		{"rate", "/embed", query, "rate_limited", Principal{ID: "x", Requests: denyLimiter{}}, nil, 429},
		{"inputs", "/embed", `{"model":"example","inputs":[{"role":"query","text":"a"},{"role":"query","text":"b"}]}`, "input_too_long", Principal{ID: "x", MaxInputs: 1}, nil, 413},
		{"bytes", "/embed", query, "input_too_long", Principal{ID: "x", MaxBytes: 10}, nil, 413},
		{"negative", "/embed", query, "internal_error", Principal{ID: "x", MaxInputs: -1}, nil, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := &proxyBackend{}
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
		})
	}
	for _, p := range []Principal{{}, {ID: "x", Requests: denyLimiter{}}} {
		b := &unreadBody{}
		h, err := Proxy(testBackend{}, ProxyOptions{Descriptor: proxyDescriptor(), Authorize: func(*http.Request) (Principal, error) { return p, nil }})
		require.NoError(t, err)
		r := httptest.NewRequestWithContext(t.Context(), "POST", "/embed", nil)
		r.Body = b
		h.ServeHTTP(httptest.NewRecorder(), r)
		assert.False(t, b.read)
	}
	b := &proxyBackend{}
	h, err := Proxy(b, ProxyOptions{Descriptor: proxyDescriptor(), Authorize: func(*http.Request) (Principal, error) { return Principal{ID: "x"}, nil }})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "POST", "/embed", strings.NewReader(query)))
	assert.Equal(t, 200, w.Code)
	assert.Equal(t, 2, b.dims)
}

func TestProxyConstructor(t *testing.T) {
	auth := func(*http.Request) (Principal, error) { return Principal{ID: "x"}, nil }
	for _, tc := range []struct {
		backend embedclient.Backend
		opts    ProxyOptions
	}{{nil, ProxyOptions{Descriptor: proxyDescriptor(), Authorize: auth}}, {testBackend{}, ProxyOptions{Descriptor: proxyDescriptor()}}, {testBackend{}, ProxyOptions{Authorize: auth}}} {
		_, err := Proxy(tc.backend, tc.opts)
		assert.Error(t, err)
	}
}

func TestProxyEndToEnd(t *testing.T) {
	var providerAuth string
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerAuth = r.Header.Get("Authorization")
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
		return Principal{ID: "device", MaxInputs: 2}, nil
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
	assert.Equal(t, "Bearer provider-key", providerAuth)
	assert.Empty(t, embedclient.Check(t.Context(), embedclient.CheckOptions{BaseURL: server.URL, Model: "example", Dimensions: 2, APIKey: "device-token"}))
	for _, tc := range []struct {
		token string
		allow bool
	}{{"wrong", true}, {"device-token", false}} {
		handler, err := Proxy(testBackend{}, ProxyOptions{Descriptor: proxyDescriptor(), AllowDocuments: tc.allow, Authorize: func(r *http.Request) (Principal, error) {
			if r.Header.Get("Authorization") != "Bearer device-token" {
				return Principal{}, errors.New("denied")
			}
			return Principal{ID: "x"}, nil
		}})
		require.NoError(t, err)
		s := httptest.NewServer(handler)
		c, e := embedclient.New(embedclient.Options{Model: model, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: s.URL, TrustPrivateNetwork: true}, APIKey: tc.token})
		require.NoError(t, e)
		_, e = c.Encode(t.Context(), 2, []embedclient.Input{{Role: embedconfig.RoleDocument, Text: "a"}})
		s.Close()
		var api *embedclient.APIError
		require.ErrorAs(t, e, &api)
		assert.True(t, api.CredentialsRejected())
	}
}
