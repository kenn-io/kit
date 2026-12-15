package embedserver

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/internal/embedassets"
)

type pingResponse struct {
	daemon.PingInfo
	Pressure pressure `json:"pressure"`
}

// Options configures the foreground server. DataDir defaults to DefaultDir,
// Listen defaults to 127.0.0.1:0, Library defaults beside the executable, and
// DefaultModel names the text model a request with an empty model gets. It
// falls back to the built-in Nomic model when empty and never changes what the
// nomic-embed-text names mean. Kenn apps pass embedlocal.Granite30MModel explicitly.
// Runtime records use the kit-embed prefix in DataDir.
type Options struct {
	Limits                                 Limits
	pairs                                  map[string]modelPair
	DataDir, Listen, Library, DefaultModel string
	// OnCPUText, if non-nil, runs once when a text model loads on the CPU
	// rather than a GPU.
	OnCPUText func()
}

// DefaultDir returns the shared per-user embeddings data directory.
func DefaultDir() (string, error) {
	return embedlocal.DefaultDir()
}

// Serve prints its loopback URL to stderr after publishing its runtime record.
// Models load on demand from installed assets. Cancellation closes connections
// and waits for active inference before native cleanup. Serve prints any
// returned error to stderr.
func Serve(ctx context.Context, opts Options) error {
	load := func(ctx context.Context, dir, library string) (engine, error) {
		return openModelsContext(ctx, dir, library, opts.DefaultModel, os.Stderr)
	}
	return serve(ctx, opts, load, daemon.Endpoint.ListenContext)
}

func serve(ctx context.Context, opts Options, load func(context.Context, string, string) (engine, error), listen func(daemon.Endpoint, context.Context) (net.Listener, error)) (err error) {
	var release func()
	defer func() {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
		if release != nil {
			release()
		}
	}()
	if err := opts.Limits.Validate(); err != nil {
		return err
	}
	admission, err := newAdmission(opts.Limits)
	if err != nil {
		return err
	}
	if opts.DataDir == "" {
		opts.DataDir, err = DefaultDir()
		if err != nil {
			return err
		}
	}
	opts.DataDir, err = filepath.Abs(opts.DataDir)
	if err != nil {
		return err
	}
	ep, err := daemon.ParseEndpoint(opts.Listen, daemon.ParseEndpointOptions{DefaultTCPAddress: "127.0.0.1:0", TCPPolicy: daemon.RequireLoopback})
	if err != nil {
		return err
	}
	if ep.IsUnix() {
		return errors.New("embeddings requires a loopback TCP endpoint")
	}
	store := daemon.RuntimeStore{Dir: opts.DataDir, Prefix: embedlocal.Service}
	lockCtx, cancelLock := context.WithTimeout(ctx, time.Second)
	release, err = store.AcquireOwnerLock(lockCtx)
	cancelLock()
	if err != nil {
		return fmt.Errorf("cannot own %s, another kennembed may be running: %w", opts.DataDir, err)
	}
	// The owner lock proves that servers which left records are gone.
	if _, err := store.CleanupDead(); err != nil {
		return fmt.Errorf("remove stale runtime records: %w", err)
	}
	if opts.Library == "" {
		executable, e := os.Executable()
		if e != nil {
			return e
		}
		opts.Library = filepath.Join(filepath.Dir(executable), embedassets.LibraryName())
	}
	if _, err := fmt.Fprintln(os.Stderr, "Starting local embeddings server..."); err != nil {
		return err
	}
	engine, err := load(ctx, opts.DataDir, opts.Library)
	if err != nil {
		return err
	}
	if m, ok := engine.(*models); ok {
		m.onCPUText = opts.OnCPUText
		m.setLimits(opts.Limits)
	}
	var path string
	defer func() {
		err = errors.Join(err, engine.Close())
		if path != "" {
			err = errors.Join(err, os.Remove(path))
		}
	}()
	listener, err := listen(ep, ctx)
	if err != nil {
		return err
	}
	defer listener.Close()
	ep.Address = listener.Addr().String()
	record := daemon.NewRuntimeRecord(embedlocal.Service, embedlocal.Version, ep)
	ping := daemon.PingInfo{OK: true, Service: record.Service, Version: record.Version, PID: record.PID}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	local := newLocal(engine)
	embeddings := local.h
	embeddings.log = os.Stderr
	if opts.pairs == nil {
		if err := opts.SetModelPairs(nil, ""); err != nil {
			return err
		}
	}
	embeddings.pairs = opts.pairs
	kitHandler := localModelHandler(local)
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: time.Minute, BaseContext: func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !allowLoopbackRequest(w, r, ep) {
				return
			}
			if r.Method == http.MethodPost && (r.URL.Path == "/v1/embed" || r.URL.Path == "/v1/embeddings" || r.URL.Path == "/v1/faces") {
				if !requireJSONContentType(w, r) {
					return
				}
				work, err := admission.begin()
				if err != nil {
					admission.reject(err)
					writeLimitError(w, r, err)
					return
				}
				defer work.release()
				r = r.WithContext(context.WithValue(r.Context(), reservationKey{}, work))
			}
			if strings.HasPrefix(r.URL.Path, "/v1/models/") {
				embeddings.describePair(w, r)
				return
			}
			switch r.URL.Path {
			case "/api/ping":
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", http.MethodGet)
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.MarshalWrite(w, pingResponse{PingInfo: ping, Pressure: admission.snapshot(engine)})
			case "/v1/models":
				if r.Method != http.MethodGet {
					w.Header().Set("Allow", "GET")
					http.Error(w, "GET required", http.StatusMethodNotAllowed)
					return
				}
				embeddings.availableModels(w, r)
			case "/v1/faces":
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", "POST")
					http.Error(w, "POST required", http.StatusMethodNotAllowed)
					return
				}
				embeddings.faces(w, r)
			case "/v1/embed":
				kitHandler.ServeHTTP(w, r)
			case "/v1/embeddings":
				if r.Method != http.MethodPost {
					w.Header().Set("Allow", "POST")
					http.Error(w, "POST required", http.StatusMethodNotAllowed)
					return
				}
				embeddings.ServeHTTP(w, r)
			default:
				http.NotFound(w, r)
			}
		}),
	}
	path, err = store.Write(record)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(os.Stderr, ep.BaseURL()+"/v1"); err != nil {
		return err
	}
	shutdown := make(chan error, 1)
	go func() { <-ctx.Done(); shutdown <- server.Close() }()
	err = server.Serve(listener)
	cancel()
	if errors.Is(err, http.ErrServerClosed) {
		err = nil
	}
	err = errors.Join(err, <-shutdown)
	// Drain decoded previews and synchronous native calls before closing models,
	// even after Close has interrupted their HTTP connections. Hold both gates
	// through cleanup.
	embeddings.previews <- struct{}{}
	embeddings.gate <- struct{}{}
	if embeddings.batches != nil {
		embeddings.batches.close()
	}
	return err
}

func allowLoopbackRequest(w http.ResponseWriter, r *http.Request, ep daemon.Endpoint) bool {
	if !isAllowedLoopbackHost(r.Host, ep) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" && !isLoopbackOrigin(origin) {
		http.Error(w, "forbidden origin", http.StatusForbidden)
		return false
	}
	return true
}

func isAllowedLoopbackHost(host string, ep daemon.Endpoint) bool {
	if ep.IsUnix() && (host == "" || strings.EqualFold(host, "unix") || strings.EqualFold(host, "localhost")) {
		return true
	}
	h := host
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		h = parsedHost
	} else {
		h = strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func isLoopbackOrigin(origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	h := u.Hostname()
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

func requireJSONContentType(w http.ResponseWriter, r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || !strings.EqualFold(mediaType, "application/json") {
		http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
		return false
	}
	return true
}
