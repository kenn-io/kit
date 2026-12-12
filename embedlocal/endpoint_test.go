package embedlocal

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/internal/embedassets"
)

func TestEndpointOllamaFallback(t *testing.T) {
	for _, tc := range []struct {
		name            string
		status          int
		backend         string
		skipOllama      bool
		stall, redirect bool
	}{
		{name: "latest", status: 200, backend: "ollama"},
		{name: "status", status: 503, backend: "local"},
		{name: "absent model", status: 404, backend: "local"},
		{name: "skip Ollama", status: 200, backend: "local", skipOllama: true},
		{name: "stalled", backend: "local", stall: true},
		{name: "redirect", backend: "local", redirect: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes atomic.Int32
			release := make(chan struct{})
			ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				probes.Add(1)
				if r.URL.Path == "/redirected" {
					return
				}
				if !assert.Equal(t, http.MethodPost, r.Method) || !assert.Equal(t, "/api/show", r.URL.Path) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				var request struct {
					Model string `json:"model"`
				}
				if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) || !assert.Equal(t, "nomic-embed-text", request.Model) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				if tc.stall {
					<-release
					return
				}
				if tc.redirect {
					http.Redirect(w, r, "/redirected", http.StatusTemporaryRedirect)
					return
				}
				w.WriteHeader(tc.status)
			}))
			defer func() { close(release); ollama.Close() }()
			dir := t.TempDir()
			backends := map[string]string{"local": localServer(t, dir, Version).URL + "/v1", "ollama": ollama.URL + "/v1"}
			// A stalled probe must leave time to discover the local server before the caller expires.
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			got, err := endpoint(ctx, Options{DataDir: dir, SkipOllama: tc.skipOllama}, ollama.URL, 2*time.Minute)
			require.NoError(t, err)
			assert.Equal(t, backends[tc.backend], got)
			if tc.skipOllama {
				assert.Zero(t, probes.Load())
			}
		})
	}
}

func TestOllamaDiscoveryRequiresRequestedTag(t *testing.T) {
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model string `json:"model"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &req)) || req.Model != TextModel {
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ollama.Close()
	opts := Options{DataDir: t.TempDir(), Model: "nomic-embed-text:v1.5"}
	local := localServer(t, opts.DataDir, Version)
	status, err := inspect(t.Context(), opts, ollama.URL)
	require.NoError(t, err)
	assert.False(t, status.OllamaAvailable)
	got, err := endpoint(t.Context(), opts, ollama.URL, time.Second)
	require.NoError(t, err)
	assert.Equal(t, local.URL+"/v1", got)
}

func TestEndpointNotFound(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		version    string
		skipOllama bool
	}{
		{"missing", http.StatusNotFound, "", false},
		{"incompatible future version", http.StatusNotFound, "3", false},
		{"skip Ollama", http.StatusOK, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer ollama.Close()
			dir := t.TempDir()
			if tc.version != "" {
				localServer(t, dir, tc.version)
			}
			_, err := endpoint(t.Context(), Options{DataDir: dir, SkipOllama: tc.skipOllama}, ollama.URL, 2*time.Minute)
			require.ErrorIs(t, err, ErrNotFound)
		})
	}
}

func TestEndpointReportsRunningIncompatibleProtocolServer(t *testing.T) {
	ollama := httptest.NewServer(http.NotFoundHandler())
	defer ollama.Close()
	dir := t.TempDir()
	localServer(t, dir, "3")
	// A running server holds the owner lock for its whole lifetime.
	release, err := (daemon.RuntimeStore{Dir: dir, Prefix: Service}).AcquireOwnerLock(t.Context())
	require.NoError(t, err)
	defer release()
	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	_, err = endpoint(ctx, Options{DataDir: dir, Executable: executable}, ollama.URL, 2*time.Minute)
	require.ErrorContains(t, err, `kennembed protocol "3"`)
	require.ErrorContains(t, err, "incompatible")
	require.ErrorContains(t, err, fmt.Sprintf("pid %d", os.Getpid()))
	require.NotErrorIs(t, err, context.DeadlineExceeded, "an incompatible running server must fail at once, not wait for readiness")
	launches, err := filepath.Glob(filepath.Join(dir, "launch.*"))
	require.NoError(t, err)
	assert.Empty(t, launches, "kit must not start a second server beside the running one")
}

func TestEndpointJoinsBaseServerForNomic(t *testing.T) {
	for _, version := range []string{"1"} {
		for _, startAllowed := range []bool{false, true} {
			t.Run(fmt.Sprintf("version=%s/start=%t", version, startAllowed), func(t *testing.T) {
				dir := t.TempDir()
				server := localServer(t, dir, version)
				store := daemon.RuntimeStore{Dir: dir, Prefix: Service}
				release, err := store.AcquireOwnerLock(t.Context())
				require.NoError(t, err)
				defer release()
				opts := Options{DataDir: dir, SkipOllama: true}
				if startAllowed {
					opts.Executable, err = os.Executable()
					require.NoError(t, err)
				}
				got, err := endpoint(t.Context(), opts, "", time.Second)
				require.NoError(t, err)
				assert.Equal(t, server.URL+"/v1", got)
				launches, err := filepath.Glob(filepath.Join(dir, "launch.*"))
				require.NoError(t, err)
				assert.Empty(t, launches)
			})
		}
	}
}

func localServer(t *testing.T, dir, version string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{Service: Service, Version: version}))
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	ep, err := daemon.ParseEndpoint(server.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
	require.NoError(t, err)
	_, err = (daemon.RuntimeStore{Dir: dir, Prefix: Service}).Write(daemon.NewRuntimeRecord(Service, version, ep))
	require.NoError(t, err)
	return server
}

func TestEndpointEarlyExit(t *testing.T) {
	ollama := httptest.NewServer(http.NotFoundHandler())
	defer ollama.Close()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "exit"), nil, 0o600))
	executable, err := os.Executable()
	require.NoError(t, err)
	t.Cleanup(func() { waitForChildren(t, dir) })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = endpoint(ctx, Options{DataDir: dir, Executable: executable}, ollama.URL, 0)
	require.ErrorContains(t, err, "ONNX Runtime library missing")
	require.ErrorContains(t, err, filepath.Join(dir, "kennembed.log"))
	assert.NotErrorIs(t, err, context.DeadlineExceeded, "child exit should end startup before the 5s context deadline")
}

func TestEndpointStartLockTimeoutExcludesStaleLog(t *testing.T) {
	ollama := httptest.NewServer(http.NotFoundHandler())
	defer ollama.Close()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "kennembed.log")
	require.NoError(t, os.WriteFile(logPath, []byte("OLD FAILURE FROM LAST WEEK\n"), 0o600))
	store := daemon.RuntimeStore{Dir: dir, Prefix: Service}
	release, acquired, err := store.TryAcquireStartLock(t.Context())
	require.NoError(t, err)
	require.True(t, acquired)
	defer release()
	executable, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond) //nolint:kennlint // deadlinetest: the held start lock makes the caller deadline the expected result
	defer cancel()
	_, err = endpoint(ctx, Options{DataDir: dir, Executable: executable}, ollama.URL, 0)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, logPath)
	assert.NotContains(t, err.Error(), "OLD FAILURE")
}

func TestEndpointJoinStartup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{{"reuse", http.StatusOK}, {"failed", http.StatusServiceUnavailable}} {
		t.Run(tc.name, func(t *testing.T) {
			opts, ollama, entered, ready := startupFixture(t, tc.status)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			first := make(chan error, 1)
			go func() { _, err := endpoint(ctx, opts, ollama, 0); first <- err }()
			var pid int
			select {
			case pid = <-entered:
			case err := <-first:
				require.FailNow(t, "initial caller returned before child registration", "%v", err)
			case <-ctx.Done():
				require.FailNow(t, "child did not register before the 5s context deadline", "%v", ctx.Err())
			}
			cancel()
			firstErr := <-first
			require.ErrorIs(t, firstErr, context.Canceled)
			joining, stopJoining := context.WithTimeout(t.Context(), 5*time.Second)
			defer stopJoining()
			done := make(chan endpointResult, 1)
			go func() {
				url, err := endpoint(joining, opts, ollama, 0)
				done <- endpointResult{url, err}
			}()
			store := daemon.RuntimeStore{Dir: opts.DataDir, Prefix: Service}
			waitForStartup(t, store)
			assert.Never(t, func() bool {
				launches, err := filepath.Glob(filepath.Join(opts.DataDir, "launch.*"))
				return err != nil || len(launches) != 1
			}, time.Second, 10*time.Millisecond, "loading must not launch another child")
			ready()
			result := <-done
			require.NotErrorIs(t, result.err, context.DeadlineExceeded, "shared startup must finish before the caller deadline")
			if tc.status == http.StatusServiceUnavailable {
				require.ErrorContains(t, result.err, "cache model.onnx: download: HTTP 503")
			} else {
				require.NoError(t, result.err)
				records, err := store.List()
				require.NoError(t, err)
				require.Len(t, records, 1)
				assert.Equal(t, pid, records[0].PID)
				assert.Equal(t, records[0].Endpoint().BaseURL()+"/v1", result.url)
			}
		})
	}
}

type endpointResult struct {
	url string
	err error
}

func startupFixture(t *testing.T, status int) (Options, string, <-chan int, func()) {
	t.Helper()
	ollama := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(ollama.Close)
	dir := t.TempDir()
	entered, release := make(chan int, 1), make(chan struct{})
	ready := sync.OnceFunc(func() { close(release) })
	gate := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pid, _ := strconv.Atoi(r.URL.Query().Get("pid"))
		select {
		case entered <- pid:
		default:
		}
		<-release
		w.WriteHeader(status)
	}))
	t.Cleanup(gate.Close)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gate"), []byte(gate.URL), 0o600))
	executable, err := os.Executable()
	require.NoError(t, err)
	t.Cleanup(func() { ready(); waitForChildren(t, dir) })
	return Options{DataDir: dir, Executable: executable}, ollama.URL, entered, ready
}

func waitForChildren(t *testing.T, dir string) {
	t.Helper()
	launches, err := filepath.Glob(filepath.Join(dir, "launch.*"))
	require.NoError(t, err)
	for _, launch := range launches {
		pid, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(launch), "launch."))
		require.NoError(t, err)
		var address string
		require.Eventually(t, func() bool {
			if !daemon.ProcessAlive(pid) {
				return true
			}
			records, err := (daemon.RuntimeStore{Dir: dir, Prefix: Service}).List()
			if err != nil {
				return false
			}
			for _, record := range records {
				if record.PID == pid {
					address = record.Endpoint().BaseURL()
					return true
				}
			}
			return false
		}, 5*time.Second, 10*time.Millisecond)
		if address != "" {
			req, err := http.NewRequestWithContext(context.WithoutCancel(t.Context()), http.MethodPost, address+"/stop", nil)
			require.NoError(t, err)
			resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
			require.NoError(t, err)
			resp.Body.Close()
		}
		require.Eventually(t, func() bool { return !daemon.ProcessAlive(pid) }, 5*time.Second, 10*time.Millisecond)
	}
}

func waitForStartup(t *testing.T, store daemon.RuntimeStore) {
	t.Helper()
	require.Eventually(t, func() bool {
		unlock, acquired, err := store.TryAcquireStartLock(t.Context())
		if acquired {
			unlock()
		}
		return err == nil && !acquired
	}, 5*time.Second, time.Millisecond)
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--data-dir":
			os.Exit(runServer(os.Args[1:]))
		case "--resolve-model":
			os.Exit(runResolveModelHelper(os.Args[1:]))
		case "--probe-gpu":
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}

func runServer(args []string) int {
	flags := pflag.NewFlagSet("server", pflag.ContinueOnError)
	dir := flags.String("data-dir", "", "")
	listen := flags.String("listen", "", "")
	modelFlag := flags.String("model", "", "")
	if flags.Parse(args) != nil || !filepath.IsAbs(*dir) || *listen != "127.0.0.1:0" {
		return 2
	}
	if *modelFlag != "" {
		if err := os.WriteFile(filepath.Join(*dir, "model.arg"), []byte(*modelFlag), 0o600); err != nil {
			return 3
		}
	}
	if err := os.WriteFile(filepath.Join(*dir, fmt.Sprintf("launch.%d", os.Getpid())), nil, 0o600); err != nil {
		return 3
	}
	store := daemon.RuntimeStore{Dir: *dir, Prefix: Service}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, err := store.AcquireOwnerLock(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 11
	}
	defer release()
	if _, err := os.Stat(filepath.Join(*dir, "exit")); err == nil {
		fmt.Fprintln(os.Stderr, "ONNX Runtime library missing")
		return 12
	}
	if gate, err := os.ReadFile(filepath.Join(*dir, "gate")); err == nil {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, fmt.Sprintf("%s?pid=%d", gate, os.Getpid()), nil)
		client := &http.Client{Timeout: 3 * time.Minute}
		resp, err := client.Do(req)
		if err != nil {
			return 8
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			fmt.Fprintln(os.Stderr, "cache model.onnx: download: HTTP 503")
			return 8
		}
	}
	listener, err := new(net.ListenConfig).Listen(context.Background(), "tcp", *listen)
	if err != nil {
		return 5
	}
	defer listener.Close()
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{Service: Service, Version: Version}))
	stop := make(chan struct{})
	mux.HandleFunc("POST /stop", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		w.(http.Flusher).Flush()
		close(stop)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	defer func() { server.Close(); <-done }()
	_, err = (daemon.RuntimeStore{Dir: *dir, Prefix: Service}).Write(daemon.NewRuntimeRecord(Service, Version, daemon.Endpoint{Network: daemon.NetworkTCP, Address: listener.Addr().String()}))
	if err != nil {
		return 6
	}
	<-stop
	return 0
}

func TestEndpointRequestedModel(t *testing.T) {
	for _, tc := range []struct {
		name, model    string
		models         []string
		found, restart bool
		status         int
		body, problem  string
	}{
		{name: "text missing from face server", model: TextModel, models: []string{FaceModel}},
		{name: "text on current server", models: []string{FaceModel, TextModel}, found: true},
		{name: "face missing from text server", model: FaceModel, models: []string{TextModel}},
		{name: "face on current server", model: FaceModel, models: []string{TextModel, FaceModel}, found: true},
		{name: "Arctic alias on current server", model: "snowflake-arctic-embed:xs", models: []string{ArcticXSModel}, found: true},
		{name: "Arctic missing", model: ArcticXSModel, models: []string{TextModel}},
		{name: "face on old server", model: FaceModel, restart: true},
		{name: "server error", model: FaceModel, status: http.StatusInternalServerError, problem: "model discovery: HTTP 500"},
		{name: "invalid response", model: FaceModel, body: `{"models":`, problem: "model discovery:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			ping := daemon.NewPingHandler(daemon.PingHandlerOptions{Service: Service, Version: Version})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/ping":
					ping.ServeHTTP(w, r)
				case "/v1/models":
					assert.Equal(t, http.MethodGet, r.Method)
					if tc.status != 0 || tc.body != "" {
						if tc.status != 0 {
							w.WriteHeader(tc.status)
						}
						_, err := w.Write([]byte(tc.body))
						assert.NoError(t, err)
						return
					}

					if tc.restart {
						http.NotFound(w, r)
						return
					}
					assert.NoError(t, json.MarshalWrite(w, struct {
						Models []string `json:"models"`
					}{tc.models}))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			ep, err := daemon.ParseEndpoint(server.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
			require.NoError(t, err)
			record := daemon.NewRuntimeRecord(Service, Version, ep)
			_, err = (daemon.RuntimeStore{Dir: dir, Prefix: Service}).Write(record)
			require.NoError(t, err)
			result, err := endpoint(t.Context(), Options{DataDir: dir, Model: tc.model, SkipOllama: true}, "", time.Second)
			if tc.problem != "" {
				require.ErrorContains(t, err, tc.problem)
				assert.NotErrorIs(t, err, ErrNotFound)
			} else if tc.restart {
				var restart *RestartRequiredError
				require.ErrorAs(t, err, &restart)
				assert.Equal(t, record.PID, restart.PID)
			} else if tc.found {
				require.NoError(t, err)
				assert.Equal(t, server.URL+"/v1", result)
			} else {
				require.ErrorIs(t, err, ErrNotFound)
			}
		})
	}
}

func TestArcticOlderServerRequiresRestart(t *testing.T) {
	dir := t.TempDir()
	modelDir, assets, err := embedassets.SelectedModel(dir, ArcticXSModel)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(modelDir, 0o700))
	for _, asset := range embedassets.RequiredAssets(assets) {
		file, err := os.Create(filepath.Join(modelDir, asset.Name))
		require.NoError(t, err)
		require.NoError(t, file.Truncate(asset.Size))
		require.NoError(t, file.Close())
	}
	localServer(t, dir, "1")
	_, err = endpoint(t.Context(), Options{DataDir: dir, Model: ArcticXSModel, SkipOllama: true}, "", time.Second)
	var restart *RestartRequiredError
	require.ErrorAs(t, err, &restart)
	assert.Equal(t, os.Getpid(), restart.PID)
	assert.ErrorContains(t, err, ArcticXSModel)
}

func TestLegacyAndDefaultDiscovery(t *testing.T) {
	t.Run("generic model on new protocol one server", func(t *testing.T) {
		dir := t.TempDir()
		mux := http.NewServeMux()
		mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{Service: Service, Version: "1"}))
		mux.HandleFunc("/v1/models", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"models":["nomic-embed-text"],"default":"` + embedassets.DefaultTextHFRef + `"}`))
		})
		server := httptest.NewServer(mux)
		defer server.Close()
		ep, err := daemon.ParseEndpoint(server.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
		require.NoError(t, err)
		_, err = (daemon.RuntimeStore{Dir: dir, Prefix: Service}).Write(daemon.NewRuntimeRecord(Service, "1", ep))
		require.NoError(t, err)
		got, err := endpoint(t.Context(), Options{DataDir: dir, SkipOllama: true, Model: "example/model:Q8_0"}, "", time.Second)
		require.NoError(t, err)
		assert.Equal(t, server.URL+"/v1", got)
	})
	t.Run("generic model on newer protocol", func(t *testing.T) {
		dir := t.TempDir()
		localServer(t, dir, "3")
		_, err := endpoint(t.Context(), Options{DataDir: dir, SkipOllama: true, Model: "example/model:Q8_0"}, "", time.Second)
		var restart *RestartRequiredError
		require.ErrorAs(t, err, &restart)
	})
	t.Run("generic model on old server", func(t *testing.T) {
		dir := t.TempDir()
		localServer(t, dir, "1")
		_, err := endpoint(t.Context(), Options{DataDir: dir, SkipOllama: true, Model: "example/model:Q8_0"}, "", time.Second)
		var restart *RestartRequiredError
		require.ErrorAs(t, err, &restart)
	})
	t.Run("generic model on old model listing", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"models":["nomic-embed-text"]}`))
		}))
		defer server.Close()
		ep, err := daemon.ParseEndpoint(server.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
		require.NoError(t, err)
		rec := daemon.NewRuntimeRecord(Service, "1", ep)
		_, err = modelEndpoint(t.Context(), rec, t.TempDir(), TextModel, "", true)
		var restart *RestartRequiredError
		require.ErrorAs(t, err, &restart)
	})
	t.Run("custom default on old server", func(t *testing.T) {
		dir := t.TempDir()
		localServer(t, dir, "1")
		_, err := endpoint(t.Context(), Options{DataDir: dir, SkipOllama: true, DefaultModel: "example/model:Q8_0"}, "", time.Second)
		var restart *RestartRequiredError
		require.ErrorAs(t, err, &restart)
	})
	for _, tc := range []struct {
		name, model, wantDefault, body string
		mismatch                       bool
	}{
		{"old server omitted default", TextModel, embedassets.DefaultTextHFRef, `{"models":["nomic-embed-text"]}`, false},
		{"Arctic default mismatch", ArcticXSModel, "example/model:Q8_0", `{"models":["snowflake-arctic-embed-xs"],"default":"` + embedassets.DefaultTextHFRef + `"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(tc.body)) }))
			defer server.Close()
			ep, err := daemon.ParseEndpoint(server.URL, daemon.ParseEndpointOptions{TCPPolicy: daemon.RequireLoopback})
			require.NoError(t, err)
			rec := daemon.NewRuntimeRecord(Service, "1", ep)
			_, err = modelEndpoint(t.Context(), rec, t.TempDir(), tc.model, tc.wantDefault, false)
			if tc.mismatch {
				var mismatch *DefaultModelError
				require.ErrorAs(t, err, &mismatch)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
