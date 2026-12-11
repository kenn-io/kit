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
	t.Helper()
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
	t.Helper()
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

// hangUp closes the connection without answering, so the client sees a
// transport error instead of a status.
func hangUp(w http.ResponseWriter) {
	hijack, ok := w.(http.Hijacker)
	if !ok {
		return
	}
	if conn, _, err := hijack.Hijack(); err == nil {
		_ = conn.Close()
	}
}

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

// A face reply carries no batch header, so it must not end the server check:
// the first text call after it still pings and learns the limit.
func TestFaceReplyDoesNotSkipTheServerCheck(t *testing.T) {
	s := &hintServer{ping: pingKitEmbed, header: "1"}
	text := s.handler(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/faces" {
			text.ServeHTTP(w, r)
			return
		}
		writeJSON(t, w, map[string]any{
			"model": embedclient.FaceModel, "revision": embedclient.FaceRevision, "recipe": embedclient.FaceRecipe,
			"data": []map[string]any{{"index": 0, "embedding": nil}},
		})
	}))
	t.Cleanup(srv.Close)
	client, err := embedclient.New(embedclient.Options{
		Model:      unitModel(),
		Deployment: embedconfig.Deployment{BaseURL: srv.URL + "/v1"},
		Batch:      embedconfig.Batch{Items: 8},
	})
	require.NoError(t, err)
	_, err = client.EmbedFaces(t.Context(), []byte("preview"), []embedclient.FaceBox{{Width: 1, Height: 1}})
	require.NoError(t, err)
	_, err = client.EmbedTexts(t.Context(), embedconfig.RoleDocument, eight)
	require.NoError(t, err)
	assert.Equal(t, []int{1, 1, 1, 1, 1, 1, 1, 1}, s.sizes)
	assert.Equal(t, 1, s.pings)
}

// A ping that answers with a final verdict other than kit-embed keeps the
// configured batch, and is not asked again.
func TestNonKitEmbedPingKeepsTheConfiguredBatch(t *testing.T) {
	for name, tc := range map[string]struct {
		ping      http.HandlerFunc
		wantPings int
	}{
		"ollama shaped 404": {http.NotFound, 1},
		"other service name": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"ok":true,"service":"other","version":"1","pid":1}`))
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := &hintServer{ping: tc.ping}
			client := hintClient(t, s)
			for range 2 {
				_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, eight)
				require.NoError(t, err)
			}
			assert.Equal(t, []int{8, 8}, s.sizes)
			if tc.wantPings > 0 {
				assert.Equal(t, tc.wantPings, s.pings, "an HTTP reply is a final verdict")
			}
		})
	}
}

// A ping that gave no verdict, by a dropped connection or a retryable status,
// is asked again on the next embed.
func TestUndecidedPingIsAskedAgainOnTheNextEmbed(t *testing.T) {
	for name, firstPing := range map[string]func(http.ResponseWriter){
		"dropped connection": hangUp,
		"retryable status":   func(w http.ResponseWriter) { w.WriteHeader(http.StatusServiceUnavailable) },
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			s := &hintServer{failFirst: true}
			s.ping = func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					firstPing(w)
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
		})
	}
}

// A successful embed settles identification, and a batch-items header from it
// shrinks the batches from the second request on.
func TestSuccessfulEmbedEndsProbing(t *testing.T) {
	for name, tc := range map[string]struct {
		header string
		sizes  []int
	}{
		"without header": {"", []int{2, 2}},
		"with header":    {"1", []int{2, 1, 1}},
	} {
		t.Run(name, func(t *testing.T) {
			s := &hintServer{header: tc.header, ping: func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }}
			client := hintClient(t, s)
			for range 2 {
				_, err := client.EmbedTexts(t.Context(), embedconfig.RoleDocument, []string{"a", "b"})
				require.NoError(t, err)
			}
			assert.Equal(t, tc.sizes, s.sizes)
			assert.Equal(t, 1, s.pings, "a successful response settles identification")
		})
	}
}

// pingStallTransport answers embeddings requests at once and holds the ping
// until its context ends. It records what the ping and the request were given.
type pingStallTransport struct {
	pingBudget    time.Duration
	requestBudget time.Duration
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
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct{ deadline, ping time.Duration }{
			{600 * time.Millisecond, 150 * time.Millisecond},
			{8 * time.Second, 2 * time.Second},
			{time.Minute, 2 * time.Second},
		} {
			func() {
				tr := &pingStallTransport{}
				client, err := embedclient.New(embedclient.Options{
					Model:      unitModel(),
					Deployment: embedconfig.Deployment{BaseURL: "http://127.0.0.1:1/v1"},
					Batch:      embedconfig.Batch{Items: 8},
					HTTP:       &http.Client{Transport: tr},
				})
				require.NoError(t, err, tc.deadline)
				ctx, cancel := context.WithTimeout(t.Context(), tc.deadline)
				defer cancel()
				_, err = client.EmbedTexts(ctx, embedconfig.RoleDocument, eight)
				require.NoError(t, err, tc.deadline)
				assert.Equal(t, tc.ping, tr.pingBudget, tc.deadline)
				assert.Equal(t, tc.deadline-tc.ping, tr.requestBudget, "%s: the request keeps the rest of the deadline", tc.deadline)
			}()
		}
	})
}
