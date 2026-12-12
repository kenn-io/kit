package embedserver

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	envHFSubprocess   = "KIT_EMBED_TEST_HF_SUBPROCESS"
	envHFCase         = "KIT_EMBED_TEST_HF_CASE"
	envHFCache        = "KIT_EMBED_TEST_HF_CACHE"
	envRequireHFShim  = "KIT_EMBED_TEST_REQUIRE_HF_SHIM"
	fakeHFCommit      = "0123456789abcdef0123456789abcdef01234567"
	fakeSlowModelSize = 256 << 10
)

type fakeHFFile struct {
	path string
	data []byte
	oid  string
}

func makeFakeHFGGUF(seed byte, totalBytes int) []byte {
	data := make([]byte, max(totalBytes, 40))
	copy(data, []byte{'G', 'G', 'U', 'F', 3, 0, 0, 0})
	for i := 8; i < len(data); i++ {
		data[i] = seed ^ byte(i)
	}
	return data
}

func newFakeHFFile(path string, seed byte, size int) fakeHFFile {
	data := makeFakeHFGGUF(seed, size)
	sum := sha256.Sum256(data)
	return fakeHFFile{
		path: path,
		data: data,
		oid:  hex.EncodeToString(sum[:]),
	}
}

type fakeHFServer struct {
	server         *httptest.Server
	repos          map[string][]fakeHFFile
	requests       atomic.Int64
	slowPath       string
	slowOnce       sync.Once
	firstChunkSent chan struct{}
	stallFirst     atomic.Bool
}

func newFakeHFServer(t *testing.T, repos map[string][]fakeHFFile, slowPath string) *fakeHFServer {
	t.Helper()
	f := &fakeHFServer{
		repos:          repos,
		slowPath:       slowPath,
		firstChunkSent: make(chan struct{}),
	}
	if slowPath != "" {
		f.stallFirst.Store(true)
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeHFServer) handle(w http.ResponseWriter, r *http.Request) {
	f.requests.Add(1)
	path := r.URL.Path

	// GET /api/models/<org>/<repo>/refs
	if rest, ok := strings.CutPrefix(path, "/api/models/"); ok {
		if repo, ok := strings.CutSuffix(rest, "/refs"); ok {
			if _, exists := f.repos[repo]; !exists {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"Repository not found"}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, map[string]any{
				"branches": []map[string]string{
					{"name": "main", "targetCommit": fakeHFCommit},
				},
			})
			return
		}
		// GET /api/models/<org>/<repo>/tree/<commit>
		if repo, commit, ok := strings.Cut(rest, "/tree/"); ok {
			files, exists := f.repos[repo]
			if !exists || commit != fakeHFCommit {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"Tree not found"}`))
				return
			}
			entries := make([]map[string]any, 0, len(files))
			for _, file := range files {
				entries = append(entries, map[string]any{
					"type": "file",
					"path": file.path,
					"oid":  file.oid,
					"lfs":  map[string]any{"oid": file.oid, "size": len(file.data)},
				})
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.MarshalWrite(w, entries)
			return
		}
	}

	// HEAD/GET /<org>/<repo>/resolve/<commit>/<file>
	parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 5)
	if len(parts) == 5 && parts[2] == "resolve" && parts[3] == fakeHFCommit {
		repo := parts[0] + "/" + parts[1]
		filePath := parts[4]
		for _, file := range f.repos[repo] {
			if file.path != filePath {
				continue
			}
			w.Header().Set("Accept-Ranges", "bytes")
			w.Header().Set("ETag", `"`+file.oid+`"`)
			w.Header().Set("Content-Type", "application/octet-stream")
			if r.Method == http.MethodHead {
				w.Header().Set("Content-Length", strconv.Itoa(len(file.data)))
				w.WriteHeader(http.StatusOK)
				return
			}

			start := 0
			status := http.StatusOK
			if rangeHdr := r.Header.Get("Range"); strings.HasPrefix(rangeHdr, "bytes=") {
				spec := strings.TrimPrefix(rangeHdr, "bytes=")
				startStr, _, _ := strings.Cut(spec, "-")
				if parsed, err := strconv.Atoi(startStr); err == nil && parsed > 0 {
					if parsed >= len(file.data) {
						w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
						return
					}
					start = parsed
					status = http.StatusPartialContent
					w.Header().Set("Content-Range", "bytes "+strconv.Itoa(start)+"-"+strconv.Itoa(len(file.data)-1)+"/"+strconv.Itoa(len(file.data)))
				}
			}
			payload := file.data[start:]
			w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
			w.WriteHeader(status)

			if f.slowPath != "" && path == f.slowPath && f.stallFirst.Swap(false) {
				f.serveSlowThenTrickle(w, r, payload)
				return
			}
			_, _ = w.Write(payload)
			return
		}
	}

	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"error":"Not found"}`))
}

func (f *fakeHFServer) serveSlowThenTrickle(w http.ResponseWriter, r *http.Request, payload []byte) {
	flusher, _ := w.(http.Flusher)
	initial := min(32<<10, len(payload))
	if _, err := w.Write(payload[:initial]); err != nil {
		return
	}
	if flusher != nil {
		flusher.Flush()
	}
	f.slowOnce.Do(func() { close(f.firstChunkSent) })

	// Trickle 1 KiB chunks (larger than total/1000 so llama.cpp checks
	// is_cancelled() on every chunk) until the client aborts.
	ticker := time.NewTicker(15 * time.Millisecond)
	defer ticker.Stop()
	for offset := initial; offset < len(payload); {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			end := min(offset+1024, len(payload))
			if _, err := w.Write(payload[offset:end]); err != nil {
				return
			}
			if flusher != nil {
				flusher.Flush()
			}
			offset = end
		}
	}
}

func nativeHFSubprocessEnv(library, cacheDir, hfHome, endpoint, testCase string) []string {
	strip := map[string]bool{
		"LLAMA_CACHE":           true,
		"HF_HOME":               true,
		"HF_HUB_CACHE":          true,
		"HUGGINGFACE_HUB_CACHE": true,
		"XDG_CACHE_HOME":        true,
		"MODEL_ENDPOINT":        true,
		"HF_ENDPOINT":           true,
		"HF_TOKEN":              true,
		"LLAMA_ARG_OFFLINE":     true,
	}
	env := make([]string, 0, len(os.Environ())+7)
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if strip[strings.ToUpper(key)] || strip[key] {
			continue
		}
		env = append(env, entry)
	}
	env = append(env,
		"LLAMA_CACHE="+cacheDir,
		"HF_HOME="+hfHome,
		"MODEL_ENDPOINT="+endpoint,
		"HF_ENDPOINT="+endpoint,
		"KIT_EMBED_TEST_LIBRARY="+library,
		envHFSubprocess+"=1",
		envHFCase+"="+testCase,
		envHFCache+"="+cacheDir,
	)
	return env
}

// TestNativeHFShim exercises the real libkennembed-hf C++ shim linked against
// llama.cpp b13171's libllama-common, pointed at a loopback httptest.Server
// with an isolated cache in t.TempDir(). Each subtest runs in a fresh
// subprocess so LLAMA_CACHE, HF_HOME, and MODEL_ENDPOINT are visible to C's
// std::getenv on Linux, macOS, and Windows (including CGO_ENABLED=0) and
// hf_cache::get_cache_directory()'s process-wide static cache stays isolated.
func TestNativeHFShim(t *testing.T) {
	library := os.Getenv("KIT_EMBED_TEST_LIBRARY")
	if library == "" {
		if os.Getenv(envRequireHFShim) != "" {
			require.FailNow(t, "KIT_EMBED_TEST_LIBRARY must be set when KIT_EMBED_TEST_REQUIRE_HF_SHIM is set")
		}
		t.Skip("set KIT_EMBED_TEST_LIBRARY for native HF shim tests")
	}
	shimPath := filepath.Join(filepath.Dir(library), hfShimLibraryName())
	require.FileExists(t, shimPath, "staged bundle must contain the compiled HF shim")

	exe, err := os.Executable()
	require.NoError(t, err)

	runSubprocess := func(t *testing.T, testCase string, srv *fakeHFServer, cacheDir string, stdin io.Reader) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		hfHome := filepath.Join(t.TempDir(), "hf-home")
		cmd := exec.CommandContext(ctx, exe, "-test.v", "-test.run=^TestNativeHFShimSubprocess$")
		cmd.Env = nativeHFSubprocessEnv(library, cacheDir, hfHome, srv.server.URL, testCase)
		if stdin != nil {
			cmd.Stdin = stdin
		}
		out, runErr := cmd.CombinedOutput()
		require.NoError(t, runErr, "subprocess %s failed:\n%s", testCase, string(out))
	}

	t.Run("quant-tagged download then offline hit", func(t *testing.T) {
		q8 := newFakeHFFile("embed-Q8_0.gguf", 0x11, 4096)
		f16 := newFakeHFFile("embed-F16.gguf", 0x22, 4096)
		srv := newFakeHFServer(t, map[string][]fakeHFFile{
			"demo/embed-gguf": {f16, q8},
		}, "")
		cacheDir := filepath.Join(t.TempDir(), "llama-cache")
		runSubprocess(t, "quant-download-and-offline-hit", srv, cacheDir, nil)
		assert.Positive(t, srv.requests.Load(), "initial download must hit fake HF server")

		// A fresh subprocess with the same cache dir must resolve offline with zero HTTP calls.
		before := srv.requests.Load()
		runSubprocess(t, "quant-offline-hit-only", srv, cacheDir, nil)
		assert.Equal(t, before, srv.requests.Load(), "offline hit must not make network requests")
	})

	t.Run("offline miss with empty cache", func(t *testing.T) {
		q8 := newFakeHFFile("embed-Q8_0.gguf", 0x11, 4096)
		srv := newFakeHFServer(t, map[string][]fakeHFFile{
			"demo/embed-gguf": {q8},
		}, "")
		cacheDir := filepath.Join(t.TempDir(), "empty-cache")
		runSubprocess(t, "offline-miss", srv, cacheDir, nil)
		assert.Zero(t, srv.requests.Load(), "offline miss must not make network requests")
	})

	t.Run("split model with all parts", func(t *testing.T) {
		part1 := newFakeHFFile("split-Q8_0-00001-of-00002.gguf", 0x31, 4096)
		part2 := newFakeHFFile("split-Q8_0-00002-of-00002.gguf", 0x32, 4096)
		srv := newFakeHFServer(t, map[string][]fakeHFFile{
			"demo/split-complete": {part1, part2},
		}, "")
		cacheDir := filepath.Join(t.TempDir(), "split-ok-cache")
		runSubprocess(t, "split-complete", srv, cacheDir, nil)
	})

	t.Run("split model with missing part", func(t *testing.T) {
		part1 := newFakeHFFile("split-Q8_0-00001-of-00002.gguf", 0x41, 4096)
		srv := newFakeHFServer(t, map[string][]fakeHFFile{
			"demo/split-missing": {part1},
		}, "")
		cacheDir := filepath.Join(t.TempDir(), "split-missing-cache")
		runSubprocess(t, "split-missing", srv, cacheDir, nil)
	})

	t.Run("upstream 404 repo arrives as Go error", func(t *testing.T) {
		srv := newFakeHFServer(t, map[string][]fakeHFFile{}, "")
		cacheDir := filepath.Join(t.TempDir(), "404-cache")
		runSubprocess(t, "upstream-404", srv, cacheDir, nil)
		assert.Positive(t, srv.requests.Load())
	})

	t.Run("cancel partway through slow download then retry completes", func(t *testing.T) {
		slowFile := newFakeHFFile("slow-Q8_0.gguf", 0x55, fakeSlowModelSize)
		srv := newFakeHFServer(t, map[string][]fakeHFFile{
			"demo/slow-model": {slowFile},
		}, "/demo/slow-model/resolve/"+fakeHFCommit+"/slow-Q8_0.gguf")

		pr, pw, err := os.Pipe()
		require.NoError(t, err)
		defer func() { _ = pr.Close() }()
		defer func() { _ = pw.Close() }()

		go func() {
			<-srv.firstChunkSent
			_ = pw.Close()
		}()

		cacheDir := filepath.Join(t.TempDir(), "cancel-cache")
		runSubprocess(t, "cancel-and-retry", srv, cacheDir, pr)
	})
}

func TestNativeHFShimSubprocess(t *testing.T) {
	if os.Getenv(envHFSubprocess) != "1" {
		t.Skip("helper subprocess for TestNativeHFShim")
	}
	library := os.Getenv("KIT_EMBED_TEST_LIBRARY")
	cacheDir := os.Getenv(envHFCache)
	require.NotEmpty(t, library)
	require.NotEmpty(t, cacheDir)

	shim, err := loadHFShim(filepath.Dir(library))
	require.NoError(t, err)
	gotCache, err := shim.cachePath()
	require.NoError(t, err)
	assert.Equal(t, filepath.Clean(cacheDir), filepath.Clean(gotCache))

	switch os.Getenv(envHFCase) {
	case "quant-download-and-offline-hit":
		want := makeFakeHFGGUF(0x11, 4096)
		resolved, err := ResolveModel(t.Context(), library, "demo/embed-gguf:Q8_0", false)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(filepath.Clean(resolved), filepath.Clean(cacheDir)), "resolved %s not under %s", resolved, cacheDir)
		assert.Equal(t, "embed-Q8_0.gguf", filepath.Base(resolved))
		gotBytes, err := os.ReadFile(resolved)
		require.NoError(t, err)
		assert.Equal(t, want, gotBytes)

		// Offline hit in the same process returns the exact same path.
		// A caller can supply a relative path to the same bundle that
		// inference opens by absolute path.
		t.Chdir(filepath.Dir(library))
		offlineResolved, err := ResolveModel(t.Context(), filepath.Base(library), "demo/embed-gguf:Q8_0", true)
		require.NoError(t, err)
		assert.Equal(t, resolved, offlineResolved)

	case "quant-offline-hit-only":
		want := makeFakeHFGGUF(0x11, 4096)
		resolved, err := ResolveModel(t.Context(), library, "demo/embed-gguf:Q8_0", true)
		require.NoError(t, err)
		assert.Equal(t, "embed-Q8_0.gguf", filepath.Base(resolved))
		gotBytes, err := os.ReadFile(resolved)
		require.NoError(t, err)
		assert.Equal(t, want, gotBytes)

	case "offline-miss":
		_, err := ResolveModel(t.Context(), library, "demo/embed-gguf:Q8_0", true)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "offline")

	case "split-complete":
		want1 := makeFakeHFGGUF(0x31, 4096)
		want2 := makeFakeHFGGUF(0x32, 4096)
		resolved, err := ResolveModel(t.Context(), library, "demo/split-complete:Q8_0", false)
		require.NoError(t, err)
		assert.Equal(t, "split-Q8_0-00001-of-00002.gguf", filepath.Base(resolved))
		got1, err := os.ReadFile(resolved)
		require.NoError(t, err)
		assert.Equal(t, want1, got1)

		part2Path := filepath.Join(filepath.Dir(resolved), "split-Q8_0-00002-of-00002.gguf")
		got2, err := os.ReadFile(part2Path)
		require.NoError(t, err)
		assert.Equal(t, want2, got2)

	case "split-missing":
		_, err := ResolveModel(t.Context(), library, "demo/split-missing:Q8_0", false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "incomplete split GGUF")
		snapshotPath := filepath.Join(cacheDir, "models--demo--split-missing", "snapshots", fakeHFCommit, "split-Q8_0-00001-of-00002.gguf")
		assert.NoFileExists(t, snapshotPath)

	case "upstream-404":
		_, err := ResolveModel(t.Context(), library, "demo/does-not-exist:Q8_0", false)
		require.Error(t, err)

	case "cancel-and-retry":
		slowFile := newFakeHFFile("slow-Q8_0.gguf", 0x55, fakeSlowModelSize)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			cancel()
			close(start)
		}()

		_, err := ResolveModel(ctx, library, "demo/slow-model:Q8_0", false)
		require.ErrorIs(t, err, context.Canceled)
		<-start

		// Neither the final snapshot file nor the finalized blob may exist after cancellation.
		repoDir := filepath.Join(cacheDir, "models--demo--slow-model")
		snapshotPath := filepath.Join(repoDir, "snapshots", fakeHFCommit, "slow-Q8_0.gguf")
		blobPath := filepath.Join(repoDir, "blobs", slowFile.oid)
		assert.NoFileExists(t, snapshotPath, "canceled download must not publish the snapshot file")
		assert.NoFileExists(t, blobPath, "canceled download must not publish the finalized blob")
		partialPath := blobPath + ".downloadInProgress"
		if info, statErr := os.Stat(partialPath); statErr == nil {
			assert.Less(t, info.Size(), int64(len(slowFile.data)), "cancellation must abort before downloading the whole file")
		}

		// A later call must complete (resuming or replacing the partial file) and produce exact bytes.
		resolved, err := ResolveModel(t.Context(), library, "demo/slow-model:Q8_0", false)
		require.NoError(t, err)
		assert.Equal(t, filepath.Clean(snapshotPath), filepath.Clean(resolved))
		gotBytes, err := os.ReadFile(resolved)
		require.NoError(t, err)
		assert.True(t, bytes.Equal(slowFile.data, gotBytes), "completed download bytes must match exact payload")

	default:
		require.FailNowf(t, "unknown subprocess test case", "%q", os.Getenv(envHFCase))
	}
}
