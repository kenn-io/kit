package httptransport

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/internal/httptransporttest"
)

func TestConfigureHTTP2HealthCheckPreservesSettings(t *testing.T) {
	for _, tc := range []struct {
		send, ping         time.Duration
		wantSend, wantPing time.Duration
	}{
		{time.Minute, 0, time.Minute, 5 * time.Second},
		{0, time.Minute, 15 * time.Second, time.Minute},
	} {
		cfg := &http.HTTP2Config{SendPingTimeout: tc.send, PingTimeout: tc.ping, MaxReadFrameSize: 32768}
		tr := &http.Transport{HTTP2: cfg}
		ConfigureHTTP2HealthCheck(tr)
		assert.Equal(t, tc.wantSend, tr.HTTP2.SendPingTimeout)
		assert.Equal(t, tc.wantPing, tr.HTTP2.PingTimeout)
		assert.Equal(t, 32768, tr.HTTP2.MaxReadFrameSize)
		assert.Equal(t, tc.send, cfg.SendPingTimeout)
		assert.Equal(t, tc.ping, cfg.PingTimeout)
	}
}

func TestHTTP2HealthCheck(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/slow" {
				time.Sleep(time.Minute)
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		server.EnableHTTP2 = true
		client := server.Client()
		client.Timeout = 2 * time.Minute
		tr := client.Transport.(*http.Transport)
		ConfigureHTTP2HealthCheck(tr)

		dials, silence := httptransporttest.InterceptFirst(tr)

		get := func(path string) {
			t.Helper()
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com"+path, nil)
			require.NoError(t, err)
			resp, err := client.Do(req)
			require.NoError(t, err)
			defer resp.Body.Close()
			require.Equal(t, 2, resp.ProtoMajor)
			require.Equal(t, http.StatusNoContent, resp.StatusCode)
		}
		get("/slow")
		require.Equal(t, int32(1), dials())

		// Lose the first connection without a FIN or reset.
		silence()
		time.Sleep(30 * time.Second)
		get("/next")
		assert.Equal(t, int32(2), dials())
	})
}
