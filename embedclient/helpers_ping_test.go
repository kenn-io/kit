package embedclient_test

import (
	"net/http"
	"net/http/httptest"
)

// newServer is httptest.NewServer for handlers that don't know the identity
// ping a loopback client sends first: it answers like Ollama, with a 404.
func newServer(h http.Handler) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	}))
}
