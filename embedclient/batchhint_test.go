package embedclient_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
)

// hintServer records the inputs of each embeddings request and the pings.
type hintServer struct {
	mu     sync.Mutex
	sizes  []int
	pings  int
	ping   http.HandlerFunc
	header string
}

func (s *hintServer) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			s.mu.Lock()
			s.pings++
			s.mu.Unlock()
			s.ping(w, r)
			return
		}
		body := readBody(t, r)
		inputs, _ := body["input"].([]any)
		s.mu.Lock()
		s.sizes = append(s.sizes, len(inputs))
		s.mu.Unlock()
		if s.header != "" {
			w.Header().Set(embedclient.BatchItemsHeader, s.header)
		}
		data := make([]map[string]any, len(inputs))
		for i := range inputs {
			data[i] = map[string]any{"index": i, "embedding": []float64{1, 0}}
		}
		writeJSON(t, w, map[string]any{"data": data})
	})
}

func hintClient(t *testing.T, s *hintServer) *embedclient.Client {
	srv := httptest.NewServer(s.handler(t))
	t.Cleanup(srv.Close)
	client, err := embedclient.New(embedclient.Options{
		Model:      unitModel(),
		Deployment: embedconfig.Deployment{BaseURL: srv.URL + "/v1"},
		Batch:      embedconfig.Batch{Items: 8},
	})
	require.NoError(t, err)
	return client
}

var eight = []string{"a", "b", "c", "d", "e", "f", "g", "h"}

func pingKitEmbed(w http.ResponseWriter, _ *http.Request) {
	_, _ = w.Write([]byte(`{"ok":true,"service":"kit-embed","version":"1","pid":1}`))
}

func TestKitEmbedPingGivesOneInputFromTheFirstRequest(t *testing.T) {
	s := &hintServer{ping: pingKitEmbed}
	_, err := hintClient(t, s).EmbedTexts(t.Context(), embedconfig.RoleDocument, eight)
	require.NoError(t, err)
	assert.Equal(t, []int{1, 1, 1, 1, 1, 1, 1, 1}, s.sizes)
	assert.Equal(t, 1, s.pings)
}

func TestOllamaShapedPingKeepsTheConfiguredBatchFromTheFirstRequest(t *testing.T) {
	s := &hintServer{ping: http.NotFound}
	client := hintClient(t, s)
	for range 2 {
		_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, eight)
		require.NoError(t, err)
	}
	assert.Equal(t, []int{8, 8}, s.sizes)
	assert.Equal(t, 1, s.pings, "an HTTP reply is a final verdict")
}

func TestOtherServiceNameKeepsTheConfiguredBatch(t *testing.T) {
	s := &hintServer{ping: func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"ok":true,"service":"other","version":"1","pid":1}`))
	}}
	_, err := hintClient(t, s).EmbedTexts(t.Context(), embedconfig.RoleDocument, eight)
	require.NoError(t, err)
	assert.Equal(t, []int{8}, s.sizes)
}

func TestFailedPingFallsBackAndTheHeaderCorrectsFromTheSecondRequest(t *testing.T) {
	s := &hintServer{header: "1", ping: func(w http.ResponseWriter, _ *http.Request) {
		hijack, ok := w.(http.Hijacker)
		require.True(t, ok)
		conn, _, err := hijack.Hijack()
		require.NoError(t, err)
		_ = conn.Close()
	}}
	client := hintClient(t, s)
	for range 2 {
		_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, eight)
		require.NoError(t, err)
	}
	assert.Equal(t, []int{8, 1, 1, 1, 1, 1, 1, 1, 1}, s.sizes)
	assert.Equal(t, 1, s.pings, "the header settles identification")
}

func TestDroppedPingIsAskedAgainOnTheNextEmbed(t *testing.T) {
	calls := 0
	s := &hintServer{}
	s.ping = func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			hijack, ok := w.(http.Hijacker)
			require.True(t, ok)
			conn, _, err := hijack.Hijack()
			require.NoError(t, err)
			_ = conn.Close()
			return
		}
		pingKitEmbed(w, r)
	}
	client := hintClient(t, s)
	for range 2 {
		_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
		require.NoError(t, err)
	}
	assert.Equal(t, []int{2, 1, 1}, s.sizes)
	assert.Equal(t, 2, s.pings)
}

func TestRetryablePingStatusIsAskedAgainOnTheNextEmbed(t *testing.T) {
	calls := 0
	s := &hintServer{}
	s.ping = func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		pingKitEmbed(w, r)
	}
	client := hintClient(t, s)
	for range 2 {
		_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
		require.NoError(t, err)
	}
	assert.Equal(t, []int{2, 1, 1}, s.sizes)
	assert.Equal(t, 2, s.pings)
}

func TestSlowPingDoesNotSpendTheCallersDeadline(t *testing.T) {
	s := &hintServer{ping: func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}}
	client := hintClient(t, s)
	ctx, cancel := context.WithTimeout(t.Context(), 600*time.Millisecond)
	defer cancel()
	_, err := client.EmbedTexts(ctx, embedconfig.RoleDocument, eight)
	require.NoError(t, err, "the probe may take a quarter of the deadline, leaving the rest for the request")
	assert.Equal(t, []int{8}, s.sizes)
}
