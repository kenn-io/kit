package embedserver

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/vector"
)

type testCache struct {
	mu     sync.Mutex
	data   map[VectorKey][]float32
	calls  int
	err    error
	result [][]float32
}

func (c *testCache) Lookup(_ context.Context, keys []VectorKey) ([][]float32, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if c.err != nil {
		return nil, c.err
	}
	if c.result != nil {
		return c.result, nil
	}
	out := make([][]float32, len(keys))
	for i, k := range keys {
		out[i] = c.data[k]
	}
	return out, nil
}

func (c *testCache) Store(_ context.Context, keys []VectorKey, values [][]float32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, k := range keys {
		c.data[k] = values[i]
	}
}

type fillStore struct{ pending []vector.Pending[int] }

func (s *fillStore) PendingForGeneration(_ context.Context, _ int, after *int, _ int) ([]vector.Pending[int], error) {
	if after != nil {
		return nil, nil
	}
	return s.pending, nil
}

func (s *fillStore) SaveVectors(_ context.Context, _ int, doc int, _ any, _ []vector.ChunkVector) error {
	// Fill revisits pending documents until SaveVectors removes them.
	for i, p := range s.pending {
		if p.Doc == doc {
			s.pending = append(s.pending[:i], s.pending[i+1:]...)
			break
		}
	}
	return nil
}

func (*fillStore) LiveGenerations(context.Context) ([]int, error) { return nil, nil }

func (*fillStore) QueryGeneration(context.Context, int, vector.Vector, int) ([]vector.Hit[int], error) {
	return nil, nil
}

func backendTexts(b *recordingBackend) []string {
	var texts []string
	for _, input := range b.inputs {
		texts = append(texts, input.Text)
	}
	return texts
}

func TestProxyLookupFill(t *testing.T) {
	cache := &testCache{data: map[VectorKey][]float32{}}
	backend := &recordingBackend{}
	h, err := Proxy(backend, ProxyOptions{Descriptor: proxyDescriptor(), Cache: cache, AllowDocuments: true, Authorize: func(r *http.Request) (Principal, error) {
		return Principal{CacheScope: r.Header.Get("Authorization")}, nil
	}})
	require.NoError(t, err)
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	client := func(scope string) *embedclient.Client {
		c, e := embedclient.New(embedclient.Options{Model: proxyDescriptor().Model, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: server.URL, TrustPrivateNetwork: true}, APIKey: scope})
		require.NoError(t, e)
		return c
	}
	fill := func(c *embedclient.Client, texts ...string) {
		s := &fillStore{}
		for i, text := range texts {
			s.pending = append(s.pending, vector.Pending[int]{Doc: i, Content: text})
		}
		enc, e := c.LookupEncodeFunc(embedconfig.RoleDocument, "")
		require.NoError(t, e)
		_, e = vector.Fill(t.Context(), s, 1, enc)
		require.NoError(t, e)
	}
	a := client("a")
	fill(a, "alpha", "beta")
	fill(a, "alpha", "beta", "gamma")
	assert.Equal(t, []string{"alpha", "beta", "gamma"}, backendTexts(backend))
	fill(client("b"), "alpha")
	assert.Equal(t, []string{"alpha", "beta", "gamma", "alpha"}, backendTexts(backend))
	space, err := proxyDescriptor().VectorIdentity()
	require.NoError(t, err)
	query, err := a.LookupEncodeFunc(embedconfig.RoleQuery, space)
	require.NoError(t, err)
	_, err = query(t.Context(), []string{"alpha"})
	require.NoError(t, err)
	assert.Len(t, backendTexts(backend), 5)
}

func TestProxyLookupAdmissionAndFailures(t *testing.T) {
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("x")))
	body := fmt.Sprintf(`{"model":"example","inputs":[{"role":"query","sha256":"%s"}]}`, hash)
	for _, tc := range []struct {
		name, body, wantCode, wantMessage string
		principal                         Principal
		auth                              error
		status                            int
		cache                             *testCache
	}{
		{"scope", body, "internal_error", "missing cache scope", Principal{}, nil, 500, nil},
		{"auth", body, "unauthorized", "", Principal{CacheScope: "a"}, errors.New("no"), 401, nil},
		{"model", strings.Replace(body, "example", "other", 1), "model_not_found", "", Principal{CacheScope: "a"}, nil, 404, nil},
		{"dimensions", strings.Replace(body, `"inputs"`, `"dimensions":3,"inputs"`, 1), "invalid_request", "", Principal{CacheScope: "a"}, nil, 400, nil},
		{"space", strings.Replace(body, `"inputs"`, `"vector_space":"other","inputs"`, 1), "invalid_request", "", Principal{CacheScope: "a"}, nil, 400, nil},
		{"role", strings.Replace(body, "query", "document", 1), "forbidden", "", Principal{CacheScope: "a"}, nil, 403, nil},
		{"role after count", strings.Replace(body, `}]}`, `},{"role":"document","sha256":"`+hash+`"}]}`, 1), "forbidden", "", Principal{CacheScope: "a", MaxInputs: 1}, nil, 403, nil},
		{"count", strings.Replace(body, `}]}`, `},{"role":"query","sha256":"`+hash+`"}]}`, 1), "input_too_long", "", Principal{CacheScope: "a", MaxInputs: 1}, nil, 413, nil},
		{"bytes", body, "input_too_long", "", Principal{CacheScope: "a", MaxBytes: 10}, nil, 413, nil},
		{"rate", body, "rate_limited", "", Principal{CacheScope: "a", Requests: &countingLimiter{}}, nil, 429, nil},
		{"error", body, "unavailable", "", Principal{CacheScope: "a"}, nil, 503, &testCache{err: errors.New("bad")}},
		{"short", body, "internal_error", "", Principal{CacheScope: "a"}, nil, 500, &testCache{result: [][]float32{}}},
		{"zero", body, "internal_error", "", Principal{CacheScope: "a"}, nil, 500, &testCache{result: [][]float32{{0, 0}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := tc.cache
			if cache == nil {
				cache = &testCache{data: map[VectorKey][]float32{}}
			}
			b := &proxyBackend{}
			h, e := Proxy(b, ProxyOptions{Descriptor: proxyDescriptor(), Cache: cache, Authorize: func(*http.Request) (Principal, error) { return tc.principal, tc.auth }})
			require.NoError(t, e)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "POST", "/lookup", strings.NewReader(tc.body)))
			assert.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), `"code":"`+tc.wantCode+`"`)
			if tc.wantMessage != "" {
				assert.Contains(t, w.Body.String(), tc.wantMessage)
				w = httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "POST", "/lookup", strings.NewReader(`{}`)))
				assert.Equal(t, 500, w.Code)
				assert.Contains(t, w.Body.String(), tc.wantMessage)
			}
			if tc.cache == nil {
				assert.Zero(t, cache.calls)
			}
		})
	}
}

func TestProxyLookupReturnsStoredBase64(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"/embed", `{"model":"example","inputs":[{"role":"query","text":"x"}]}`},
		{"/embeddings", `{"model":"example","input":"x","input_type":"query"}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			cache := &testCache{data: map[VectorKey][]float32{}}
			backend := &recordingBackend{}
			auth := func(*http.Request) (Principal, error) { return Principal{CacheScope: "a"}, nil }
			h, err := Proxy(backend, ProxyOptions{Descriptor: proxyDescriptor(), Cache: cache, Authorize: auth})
			require.NoError(t, err)
			embed := httptest.NewRecorder()
			h.ServeHTTP(embed, httptest.NewRequestWithContext(t.Context(), "POST", tc.path, strings.NewReader(tc.body)))
			require.Equal(t, 200, embed.Code, embed.Body.String())
			hash := fmt.Sprintf("%x", sha256.Sum256([]byte("x")))
			body := fmt.Sprintf(`{"model":"example","encoding_format":"base64","inputs":[{"role":"query","sha256":"%s"}]}`, hash)
			lookup := httptest.NewRecorder()
			h.ServeHTTP(lookup, httptest.NewRequestWithContext(t.Context(), "POST", "/lookup", strings.NewReader(body)))
			assert.Equal(t, 200, lookup.Code)
			assert.Contains(t, lookup.Body.String(), `"embedding":"mpkZP83MTD8="`)
			assert.Len(t, backendTexts(backend), 1)
		})
	}
}

func TestProxyLookupWithoutCache(t *testing.T) {
	h, err := Proxy(&recordingBackend{}, ProxyOptions{Descriptor: proxyDescriptor(), Authorize: func(*http.Request) (Principal, error) { return Principal{CacheScope: "a"}, nil }})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "POST", "/lookup", strings.NewReader(`{}`)))
	assert.Equal(t, 404, w.Code)
	w = httptest.NewRecorder()
	Handler(&recordingBackend{}, []string{"example"}).ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "POST", "/lookup", strings.NewReader(`{}`)))
	assert.Equal(t, 404, w.Code)

	authCalled := false
	cached, err := Proxy(&recordingBackend{}, ProxyOptions{
		Descriptor: proxyDescriptor(),
		Cache:      &testCache{data: map[VectorKey][]float32{}},
		Authorize: func(*http.Request) (Principal, error) {
			authCalled = true
			return Principal{}, errors.New("denied")
		},
	})
	require.NoError(t, err)
	w = httptest.NewRecorder()
	cached.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/lookup", nil))
	assert.Equal(t, 405, w.Code)
	assert.Equal(t, "POST", w.Header().Get("Allow"))
	assert.False(t, authCalled)
}

func TestProxyLookupSplitsAndDeduplicates(t *testing.T) {
	cache := &testCache{data: map[VectorKey][]float32{}}
	backend := &recordingBackend{byLength: true}
	h, err := Proxy(backend, ProxyOptions{Descriptor: proxyDescriptor(), Cache: cache, AllowDocuments: true, Authorize: func(*http.Request) (Principal, error) {
		return Principal{CacheScope: "a", MaxInputs: 1}, nil
	}})
	require.NoError(t, err)
	server := httptest.NewServer(h)
	t.Cleanup(server.Close)
	c, err := embedclient.New(embedclient.Options{Model: proxyDescriptor().Model, Batch: embedconfig.Batch{Items: 3}, Deployment: embedconfig.Deployment{API: embedconfig.APIKit, BaseURL: server.URL, TrustPrivateNetwork: true}})
	require.NoError(t, err)
	enc, err := c.LookupEncodeFunc(embedconfig.RoleDocument, "")
	require.NoError(t, err)
	_, err = enc(t.Context(), []string{"hit"})
	require.NoError(t, err)
	backend.inputs = nil
	got, err := enc(t.Context(), []string{"cold", "hit", "other", "cold", "other"})
	require.NoError(t, err)
	assert.Equal(t, [][]float32{{4, 1}, {3, 1}, {5, 1}, {4, 1}, {5, 1}}, got)
	assert.NotSame(t, &got[0][0], &got[3][0])
	assert.NotSame(t, &got[2][0], &got[4][0])
	assert.Equal(t, []string{"cold", "other"}, backendTexts(backend))
}

func TestProxyLookupScopeIsolation(t *testing.T) {
	cache := &testCache{data: map[VectorKey][]float32{}}
	h, err := Proxy(&recordingBackend{}, ProxyOptions{Descriptor: proxyDescriptor(), Cache: cache, AllowDocuments: true, Authorize: func(r *http.Request) (Principal, error) {
		return Principal{CacheScope: r.Header.Get("X-Scope")}, nil
	}})
	require.NoError(t, err)
	embed := httptest.NewRecorder()
	req := httptest.NewRequestWithContext(t.Context(), "POST", "/embed", strings.NewReader(`{"model":"example","inputs":[{"role":"query","text":"x"}]}`))
	req.Header.Set("X-Scope", "a")
	h.ServeHTTP(embed, req)
	require.Equal(t, 200, embed.Code)
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("x")))
	body := fmt.Sprintf(`{"model":"example","inputs":[{"role":"query","sha256":"%s"}]}`, hash)
	lookup := httptest.NewRecorder()
	req = httptest.NewRequestWithContext(t.Context(), "POST", "/lookup", strings.NewReader(body))
	req.Header.Set("X-Scope", "b")
	h.ServeHTTP(lookup, req)
	require.Equal(t, 200, lookup.Code)
	assert.JSONEq(t, `{"model":"example","data":[],"missing":[0]}`, lookup.Body.String())
	body = fmt.Sprintf(`{"model":"example","inputs":[{"role":"document","sha256":"%s"}]}`, hash)
	lookup = httptest.NewRecorder()
	req = httptest.NewRequestWithContext(t.Context(), "POST", "/lookup", strings.NewReader(body))
	req.Header.Set("X-Scope", "a")
	h.ServeHTTP(lookup, req)
	require.Equal(t, 200, lookup.Code)
	assert.JSONEq(t, `{"model":"example","data":[],"missing":[0]}`, lookup.Body.String())
}

func TestProxyLookupInvalidHashIndex(t *testing.T) {
	hash := fmt.Sprintf("%x", sha256.Sum256([]byte("x")))
	for _, bad := range []string{"bad", strings.Repeat("A", 64), strings.Repeat("g", 64)} {
		t.Run(bad, func(t *testing.T) {
			cache := &testCache{data: map[VectorKey][]float32{}}
			h, err := Proxy(&proxyBackend{}, ProxyOptions{Descriptor: proxyDescriptor(), Cache: cache, Authorize: func(*http.Request) (Principal, error) { return Principal{CacheScope: "a"}, nil }})
			require.NoError(t, err)
			body := fmt.Sprintf(`{"model":"example","inputs":[{"role":"query","sha256":"%s"},{"role":"query","sha256":"%s"}]}`, hash, bad)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), "POST", "/lookup", strings.NewReader(body)))
			assert.Equal(t, 400, w.Code)
			assert.Contains(t, w.Body.String(), "invalid sha256 at input 1")
			assert.Zero(t, cache.calls)
		})
	}
}
