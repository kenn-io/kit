package embedclient_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedconfig"
	"go.kenn.io/kit/internal/httptransporttest"
)

func TestEmbedCustomDefaultAndCallerTransport(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, map[string]any{
			"data": []map[string]any{{"index": 0, "embedding": []float64{1, 0}}},
		})
	}))
	t.Cleanup(server.Close)
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	customErr := errors.New("custom transport")
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, customErr
	})
	opts := embedclient.Options{Model: unitModel(), Deployment: embedconfig.Deployment{BaseURL: server.URL}}
	client, err := embedclient.New(opts)
	require.NoError(t, err)
	_, err = client.Embed(t.Context(), oneText())
	require.ErrorIs(t, err, customErr)

	tr := server.Client().Transport.(*http.Transport)
	tr.HTTP2 = &http.HTTP2Config{PingTimeout: time.Minute}
	opts.HTTP = server.Client()
	client, err = embedclient.New(opts)
	require.NoError(t, err)
	_, err = client.Embed(t.Context(), oneText())
	require.NoError(t, err)
	assert.Same(t, tr, opts.HTTP.Transport)
	assert.Zero(t, tr.HTTP2.SendPingTimeout)
	assert.Equal(t, time.Minute, tr.HTTP2.PingTimeout)
}

func TestEmbedReplacesSilentHTTP2Connection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, 2, r.ProtoMajor)
			writeJSON(t, w, map[string]any{
				"data": []map[string]any{{"index": 0, "embedding": []float64{1, 0}}},
			})
		}))
		server.EnableHTTP2 = true
		tr := server.Client().Transport.(*http.Transport)
		cfg := &http.HTTP2Config{}
		tr.HTTP2 = cfg
		dials, silence := httptransporttest.InterceptFirst(tr)

		old := http.DefaultTransport
		http.DefaultTransport = tr
		defer func() { http.DefaultTransport = old }()
		embed := func() {
			t.Helper()
			client, err := embedclient.New(embedclient.Options{
				Model:      unitModel(),
				Deployment: embedconfig.Deployment{BaseURL: "https://example.com"},
			})
			require.NoError(t, err)
			_, err = client.Embed(t.Context(), oneText())
			require.NoError(t, err)
		}
		embed()
		embed()
		require.Equal(t, int32(1), dials())

		silence()
		time.Sleep(30 * time.Second)
		embed()
		assert.Equal(t, int32(2), dials())
		assert.Same(t, cfg, tr.HTTP2)
		assert.Zero(t, cfg.SendPingTimeout)
		assert.Zero(t, cfg.PingTimeout)
	})
}
