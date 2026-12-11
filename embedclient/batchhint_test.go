package embedclient_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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
	// failFirst answers the first embeddings request with a 400.
	failFirst bool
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
		fail := s.failFirst && len(s.sizes) == 1
		s.mu.Unlock()
		if fail {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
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
	s := &hintServer{failFirst: true}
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
	_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
	require.Error(t, err)
	_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
	require.NoError(t, err)
	assert.Equal(t, []int{2, 1, 1}, s.sizes)
	assert.Equal(t, 2, s.pings)
}

func TestRetryablePingStatusIsAskedAgainOnTheNextEmbed(t *testing.T) {
	calls := 0
	s := &hintServer{failFirst: true}
	s.ping = func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		pingKitEmbed(w, r)
	}
	client := hintClient(t, s)
	_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
	require.Error(t, err)
	_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
	require.NoError(t, err)
	assert.Equal(t, []int{2, 1, 1}, s.sizes)
	assert.Equal(t, 2, s.pings)
}

func TestSuccessfulEmbedWithoutHeaderEndsProbing(t *testing.T) {
	s := &hintServer{ping: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }}
	client := hintClient(t, s)
	for range 2 {
		_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
		require.NoError(t, err)
	}
	assert.Equal(t, 1, s.pings, "a successful response settles identification")
}

// pingStallTransport answers embeddings requests at once and holds the ping
// until its context ends. It records what the ping and the request were given.
type pingStallTransport struct {
	pingBudget    time.Duration
	requestBudget time.Duration
	sizes         []int
}

func (p *pingStallTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	deadline, _ := req.Context().Deadline()
	if strings.HasSuffix(req.URL.Path, "/api/ping") {
		p.pingBudget = time.Until(deadline)
		<-req.Context().Done()
		return nil, req.Context().Err()
	}
	p.requestBudget = time.Until(deadline)
	var body struct {
		Input []any `json:"input"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return nil, err
	}
	p.sizes = append(p.sizes, len(body.Input))
	data := make([]map[string]any, len(body.Input))
	for i := range data {
		data[i] = map[string]any{"index": i, "embedding": []float64{1, 0}}
	}
	payload, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(payload)), Request: req}, nil
}

// A stalled ping gets a quarter of the caller's deadline, or two seconds, and
// the request keeps the rest. The clock is virtual, so the waits are exact.
func TestSlowPingDoesNotSpendTheCallersDeadline(t *testing.T) {
	for _, tc := range []struct{ deadline, ping time.Duration }{
		{600 * time.Millisecond, 150 * time.Millisecond},
		{4 * time.Second, time.Second},
		{time.Minute, 2 * time.Second},
	} {
		t.Run(tc.deadline.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				tr := &pingStallTransport{}
				client, err := embedclient.New(embedclient.Options{
					Model:      unitModel(),
					Deployment: embedconfig.Deployment{BaseURL: "http://127.0.0.1:1/v1"},
					Batch:      embedconfig.Batch{Items: 8},
					HTTP:       &http.Client{Transport: tr},
				})
				require.NoError(t, err)
				ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
				defer cancel()
				start := time.Now()
				_, err = client.EmbedTexts(ctx, embedconfig.RoleDocument, eight)
				require.NoError(t, err)
				assert.Equal(t, tc.ping, tr.pingBudget)
				assert.Equal(t, tc.ping, time.Since(start), "the stalled ping ends at its own budget")
				assert.Equal(t, tc.deadline-tc.ping, tr.requestBudget, "the request keeps the rest of the deadline")
				assert.Equal(t, []int{8}, tr.sizes, "the configured first batch is unchanged")
			})
		})
	}
}
