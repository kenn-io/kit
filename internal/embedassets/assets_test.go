package embedassets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCacheVerifiedAndOffline(t *testing.T) {
	data := "public model fixture"
	digest := sha256.Sum256([]byte(data))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(data)) }))
	a := Asset{Name: "model", URL: server.URL, Digest: hex.EncodeToString(digest[:]), Size: int64(len(data))}
	dir := t.TempDir()
	require.NoError(t, CacheAsset(t.Context(), server.Client(), dir, a))
	server.Close()
	require.NoError(t, CacheAsset(t.Context(), server.Client(), dir, a))
	got, err := os.ReadFile(filepath.Join(dir, "model"))
	require.NoError(t, err)
	assert.Equal(t, data, string(got))
}

func TestCacheRejectsBadDownloads(t *testing.T) {
	digest := sha256.Sum256([]byte("valid"))
	dir := t.TempDir()
	path := filepath.Join(dir, "model")
	require.NoError(t, os.WriteFile(path, []byte("old corrupt cache"), 0o600))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("wrong")) }))
	defer server.Close()
	a := Asset{Name: "model", URL: server.URL, Digest: hex.EncodeToString(digest[:]), Size: 5}
	require.Error(t, CacheAsset(t.Context(), server.Client(), dir, a))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "old corrupt cache", string(got))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestDownloadAssetRetries(t *testing.T) {
	data := []byte("a complete model")
	digest := sha256.Sum256(data)
	for _, tc := range []struct {
		name      string
		statuses  []int
		failure   error
		wantCalls int
		wantError string
	}{
		{name: "interrupted then unavailable", statuses: []int{0, 503, 200}, wantCalls: 3},
		{name: "expired redirect", statuses: []int{618, 200}, wantCalls: 2},
		{name: "short response", statuses: []int{-1, 200}, wantCalls: 2},
		{name: "digest mismatch", statuses: []int{-2}, wantCalls: 1, wantError: "asset size or SHA-256 mismatch"},
		{name: "missing", statuses: []int{404}, wantCalls: 1, wantError: "model: HTTP 404 Not Found"},
		{name: "non-retryable 600", statuses: []int{600}, wantCalls: 1, wantError: "model: HTTP 600"},
		{name: "exhausted", statuses: []int{503, 503, 503, 503}, wantCalls: 4, wantError: "gave up after 4 tries"},
		{name: "refused", failure: &net.OpError{Op: "dial", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}, wantCalls: 1},
		{name: "reset", failure: &net.OpError{Op: "write", Err: os.NewSyscallError("write", syscall.ECONNRESET)}, wantCalls: 4},
		{name: "Windows reset", failure: &net.OpError{Op: "read", Err: os.NewSyscallError("read", syscall.Errno(10054))}, wantCalls: 4},
		{name: "EOF", failure: io.EOF, wantCalls: 4},
		{name: "unexpected EOF", failure: io.ErrUnexpectedEOF, wantCalls: 4},
		{name: "timeout", failure: &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}, wantCalls: 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					status := tc.statuses[calls]
					calls++
					switch status {
					case 0:
						w.Header().Set("Content-Length", strconv.Itoa(len(data)))
						_, _ = w.Write(data[:2*len(data)/3])
					case -1:
						_, _ = w.Write(data[:4])
					case -2:
						_, _ = w.Write(bytes.Repeat([]byte("x"), len(data)))
					default:
						w.WriteHeader(status)
						if status == 200 {
							_, _ = w.Write(data)
						}
					}
				}))
				client := server.Client()
				var transport *errorTransport
				if tc.failure != nil {
					transport = &errorTransport{err: tc.failure}
					client = &http.Client{Transport: transport}
				}
				dir := t.TempDir()
				var progress bytes.Buffer
				err := DownloadAsset(t.Context(), client, dir, Asset{Name: "model", URL: server.URL, Digest: hex.EncodeToString(digest[:]), Size: int64(len(data))}, &progress)
				if tc.failure != nil {
					require.ErrorIs(t, err, tc.failure)
					calls = transport.calls
				} else if tc.wantError != "" {
					require.ErrorContains(t, err, tc.wantError)
				} else {
					require.NoError(t, err)
					got, err := os.ReadFile(filepath.Join(dir, "model"))
					require.NoError(t, err)
					assert.Equal(t, data, got)
					assert.Equal(t, len(data), progress.Len())
				}
				assert.Equal(t, tc.wantCalls, calls)
			})
		})
	}
}

func TestDownloadAssetCancellation(t *testing.T) {
	for _, duringBody := range []bool{true, false} {
		name := "retry wait"
		if duringBody {
			name = "body read"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				calls := 0
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls++
					if !duringBody {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					_, _ = w.Write([]byte("partial"))
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					panic(http.ErrAbortHandler)
				}))
				client := server.Client()
				digest := sha256.Sum256([]byte("complete model"))
				a := Asset{Name: "model", URL: server.URL, Digest: hex.EncodeToString(digest[:]), Size: int64(len("complete model"))}
				done := make(chan error, 1)
				dir := t.TempDir()
				go func() { done <- CacheAsset(ctx, client, dir, a) }()
				synctest.Wait()
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
				if !duringBody {
					assert.Equal(t, 1, calls)
				}
				assert.Zero(t, time.Since(start))
			})
		})
	}
}

func TestVerifyStopsAfterSizeLimit(t *testing.T) {
	reader := strings.NewReader("valid trailing")
	digest := sha256.Sum256([]byte("vali"))
	require.Error(t, verify(reader, io.Discard, Asset{Size: 4, Digest: hex.EncodeToString(digest[:])}))
	assert.Equal(t, 9, reader.Len())
}

func TestMissingModel(t *testing.T) {
	digest := sha256.Sum256([]byte("valid"))
	for _, tc := range []struct {
		name, data             string
		directory, absent      bool
		verifyContent, missing bool
	}{
		{name: "wrong bytes verified", data: "wrong", verifyContent: true, missing: true},
		{name: "wrong bytes metadata", data: "wrong"},
		{name: "short model", data: "tiny", missing: true},
		{name: "model directory", directory: true, missing: true},
		{name: "missing file", absent: true, missing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			asset := Asset{Name: "model.onnx", Digest: hex.EncodeToString(digest[:]), Size: 5}
			path := filepath.Join(dir, asset.Name)
			if tc.directory {
				require.NoError(t, os.Mkdir(path, 0o700))
				info, err := os.Stat(path)
				require.NoError(t, err)
				asset.Size = info.Size()
			} else if !tc.absent {
				require.NoError(t, os.WriteFile(path, []byte(tc.data), 0o600))
			}
			missing, err := MissingModel(dir, []Asset{asset}, tc.verifyContent)
			require.NoError(t, err)
			if tc.missing {
				assert.Equal(t, []Asset{asset}, missing)
			} else {
				assert.Empty(t, missing)
			}
			if !tc.directory && !tc.absent {
				assert.FileExists(t, path)
			}
		})
	}
}

func TestModelPinsDiscoveryAndLoading(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "nomic-embed-text-v1.5", revision)
	assert.Equal(t, dir, ModelDir(root))
	for _, platform := range []struct {
		goos, goarch string
		gguf         bool
	}{
		{"darwin", "amd64", false},
		{"darwin", "arm64", true},
		{"linux", "amd64", true},
		{"linux", "arm64", true},
		{"windows", "amd64", true},
		{"windows", "arm64", false},
	} {
		goos := platform.goos + "/" + platform.goarch
		assets := modelAssetsFor(platform.goos, platform.goarch)
		assert.Equal(t, "https://huggingface.co/nomic-ai/nomic-embed-text-v1.5/resolve/"+revision+"/onnx/model_fp16.onnx", assets[0].URL)
		assert.Equal(t, "https://huggingface.co/nomic-ai/nomic-embed-text-v1.5/resolve/"+revision+"/tokenizer.json", assets[1].URL)
		if !platform.gguf {
			assert.Len(t, assets, 2, goos)
			continue
		}
		require.Len(t, assets, 3, goos)
		assert.Equal(t, Asset{Name: "model.gguf", URL: "https://huggingface.co/nomic-ai/nomic-embed-text-v1.5-GGUF/resolve/" + ggufRevision + "/nomic-embed-text-v1.5.f16.gguf", Digest: "f7af6f66802f4df86eda10fe9bbcfc75c39562bed48ef6ace719a251cf1c2fdb", Size: 274290560, Optional: true, Engine: "llama"}, assets[2])
	}

	previousAssets := modelCatalog[0].Assets
	digest := sha256.Sum256([]byte("valid"))
	modelCatalog[0].Assets = []Asset{
		{Name: "model.onnx", Digest: hex.EncodeToString(digest[:]), Size: 5, Engine: "ort"},
		{Name: "model.gguf", Digest: hex.EncodeToString(digest[:]), Size: 5, Optional: true, Engine: "llama"},
	}
	t.Cleanup(func() { modelCatalog[0].Assets = previousAssets })
	require.NoError(t, os.MkdirAll(dir, 0o700))
	path := filepath.Join(dir, "model.onnx")
	require.NoError(t, os.WriteFile(path, []byte("bad"), 0o600))
	assert.False(t, ModelAvailable(root, TextModel))
	require.NoError(t, os.WriteFile(path, []byte("wrong"), 0o600))
	assert.True(t, ModelAvailable(root, TextModel), "discovery checks completeness without hashing")
	_, err := InstalledModel(root, TextModel)
	require.ErrorContains(t, err, "missing or corrupt model.onnx")
	require.NoError(t, os.WriteFile(path, []byte("valid"), 0o600))
	loaded, err := InstalledModel(root, TextModel)
	require.NoError(t, err, "the optional GGUF model is not required")
	assert.Equal(t, dir, loaded)

	_, err = InstalledAsset(root, "", "unknown.bin")
	require.ErrorContains(t, err, TextModel+" pins no unknown.bin")

	gguf := filepath.Join(dir, "model.gguf")
	if !supportsGGUF(runtime.GOOS, runtime.GOARCH) {
		_, err = InstalledAsset(root, TextModel, "model.gguf")
		require.ErrorContains(t, err, "pins no model.gguf")
		return
	}
	_, err = InstalledAsset(root, TextModel, "model.gguf")
	require.ErrorContains(t, err, "model.gguf is missing or corrupt")
	require.NoError(t, os.WriteFile(gguf, []byte("wrong"), 0o600))
	_, err = InstalledAsset(root, TextModel, "model.gguf")
	require.ErrorContains(t, err, "model.gguf is missing or corrupt")
	require.NoError(t, os.WriteFile(gguf, []byte("valid"), 0o600))
	verified, err := InstalledAsset(root, TextModel, "model.gguf")
	require.NoError(t, err)
	assert.Equal(t, gguf, verified)
}

func TestDownloadRetryAfter(t *testing.T) {
	for _, tt := range []struct {
		name    string
		limit   string
		status  int
		exhaust bool
		header  func(time.Time) string
		wait    time.Duration
		maxWait time.Duration
	}{
		{name: "large delay", header: func(time.Time) string { return "86400" }, exhaust: true},
		{name: "service unavailable", status: http.StatusServiceUnavailable, header: func(time.Time) string { return "1" }, wait: time.Second, maxWait: 2 * time.Second},
		{name: "date", header: func(now time.Time) string { return now.Add(5 * time.Second).UTC().Format(http.TimeFormat) }, wait: 5 * time.Second},
		{name: "past date", header: func(now time.Time) string { return now.Add(-time.Minute).UTC().Format(http.TimeFormat) }},
		{name: "121 second reset", limit: `"resolvers";r=0;t=121`, wait: time.Minute, maxWait: time.Minute + time.Second},
		{name: "remaining", limit: `"resolvers";r=1;t=30`, maxWait: 2 * time.Second},
		{name: "longer retry after", limit: `"resolvers";r=0;t=5`, header: func(time.Time) string { return "30" }, wait: 30 * time.Second},
		{name: "longer reset", limit: `"api";r=1;t=60, "resolvers";t=30;r=0`, header: func(time.Time) string { return "5" }, wait: 30 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				calls := 0
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls++
					if calls == 1 || tt.exhaust {
						if tt.limit != "" {
							w.Header().Set("RateLimit", tt.limit)
						}
						if tt.header != nil {
							w.Header().Set("Retry-After", tt.header(start))
						}
						status := tt.status
						if status == 0 {
							status = http.StatusTooManyRequests
						}
						w.WriteHeader(status)
						return
					}
					_, _ = w.Write([]byte("model"))
				}))
				sum := sha256.Sum256([]byte("model"))
				err := DownloadAsset(t.Context(), server.Client(), t.TempDir(), Asset{Name: "model", URL: server.URL, Size: 5, Digest: hex.EncodeToString(sum[:])}, nil)
				if tt.exhaust {
					require.ErrorContains(t, err, "model: gave up after 4 tries: HTTP 429 Too Many Requests; server asked to wait 24h0m0s")
					assert.Equal(t, 4, calls)
					assert.Equal(t, 3*time.Minute, time.Since(start))
					return
				}
				require.NoError(t, err)
				assert.Equal(t, 2, calls)
				assert.Positive(t, time.Since(start))
				assert.GreaterOrEqual(t, time.Since(start), tt.wait)
				if tt.maxWait > 0 {
					assert.Less(t, time.Since(start), tt.maxWait)
				}
			})
		})
	}
}

func TestRetryAfterOverflow(t *testing.T) {
	wait, ok := retryAfter("18446744073709551616")
	assert.True(t, ok)
	assert.Equal(t, time.Duration(math.MaxInt64), wait)
}

func TestDownloadAssetRetriesExpiredRedirectFromOriginalURL(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		data := []byte("verified release archive")
		digest := sha256.Sum256(data)
		var releaseCalls, expiredCalls, freshCalls int
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/release/bundle.tar.gz":
				releaseCalls++
				if releaseCalls == 1 {
					http.Redirect(w, r, "/cdn/expired", http.StatusFound)
					return
				}
				http.Redirect(w, r, "/cdn/fresh", http.StatusFound)
			case "/cdn/expired":
				expiredCalls++
				w.WriteHeader(statusExpiredRedirect)
			case "/cdn/fresh":
				freshCalls++
				_, _ = w.Write(data)
			default:
				http.NotFound(w, r)
			}
		}))
		client := server.Client()
		dir := t.TempDir()
		asset := Asset{
			Name:   "bundle.tar.gz",
			URL:    server.URL + "/release/bundle.tar.gz",
			Digest: hex.EncodeToString(digest[:]),
			Size:   int64(len(data)),
		}
		require.NoError(t, DownloadAsset(t.Context(), client, dir, asset, nil))
		got, err := os.ReadFile(filepath.Join(dir, asset.Name))
		require.NoError(t, err)
		assert.Equal(t, data, got)
		assert.Equal(t, 2, releaseCalls)
		assert.Equal(t, 1, expiredCalls)
		assert.Equal(t, 1, freshCalls)
	})
}

func TestBundleAsset(t *testing.T) {
	version := strings.TrimPrefix(BundleTag, "v")
	seenDigests := make(map[string]struct{}, 6)
	for _, tc := range []struct {
		goos, goarch, suffix string
	}{
		{"darwin", "amd64", ".tar.gz"},
		{"darwin", "arm64", ".tar.gz"},
		{"linux", "amd64", ".tar.gz"},
		{"linux", "arm64", ".tar.gz"},
		{"windows", "amd64", ".zip"},
		{"windows", "arm64", ".zip"},
	} {
		t.Run(tc.goos+"/"+tc.goarch, func(t *testing.T) {
			bundle, err := PinnedBundle(tc.goos, tc.goarch)
			require.NoError(t, err)
			asset, err := BundleAsset(tc.goos, tc.goarch)
			require.NoError(t, err)
			assert.Equal(t, bundle.Asset, asset)
			wantName := "kennembed_" + version + "_" + tc.goos + "_" + tc.goarch + tc.suffix
			assert.Equal(t, wantName, asset.Name)
			assert.Equal(t, "https://github.com/kenn-io/kit/releases/download/"+BundleTag+"/"+wantName, asset.URL)
			assert.Positive(t, asset.Size)
			switch tc.goos {
			case "darwin":
				assert.Equal(t, []string{"libonnxruntime.1.23.2.dylib"}, bundle.NativeFiles)
			case "linux":
				assert.Equal(t, []string{"libonnxruntime.so.1.23.2"}, bundle.NativeFiles)
			case "windows":
				assert.Equal(t, []string{"onnxruntime.dll", "msvcp140.dll", "msvcp140_1.dll", "vcruntime140.dll", "vcruntime140_1.dll"}, bundle.NativeFiles)
			}
			cachedSets := CachedBundleNativeFiles(tc.goos, tc.goarch)
			assert.Contains(t, cachedSets, bundle.NativeFiles)
			assert.Contains(t, cachedSets, nativeFilesFor(tc.goos))
			decoded, err := hex.DecodeString(asset.Digest)
			require.NoError(t, err)
			assert.Len(t, decoded, sha256.Size)
			assert.Equal(t, strings.ToLower(asset.Digest), asset.Digest)
			assert.NotContains(t, seenDigests, asset.Digest)
			seenDigests[asset.Digest] = struct{}{}
		})
	}
	for _, tc := range []struct{ goos, goarch string }{
		{"freebsd", "amd64"},
		{"linux", "386"},
	} {
		t.Run("unsupported/"+tc.goos+"/"+tc.goarch, func(t *testing.T) {
			asset, err := BundleAsset(tc.goos, tc.goarch)
			require.ErrorContains(t, err, tc.goos+"/"+tc.goarch)
			assert.Zero(t, asset)
		})
	}
}

func TestPinnedBundleFromWithoutIntelMac(t *testing.T) {
	bundles := map[BundlePlatform]Bundle{
		{GOOS: "darwin", GOARCH: "arm64"}: {
			Asset:       Asset{Name: "kennembed_1.32.0_darwin_arm64.tar.gz", Digest: strings.Repeat("a", 64), Size: 100},
			NativeFiles: []string{"libonnxruntime.1.32.0.dylib"},
		},
	}
	_, err := PinnedBundleFrom(bundles, "darwin", "amd64")
	require.EqualError(t, err, "kennembed does not support Intel Macs")

	armBundle, err := PinnedBundleFrom(bundles, "darwin", "arm64")
	require.NoError(t, err)
	assert.Equal(t, "kennembed_1.32.0_darwin_arm64.tar.gz", armBundle.Asset.Name)

	_, err = PinnedBundleFrom(bundles, "freebsd", "amd64")
	require.EqualError(t, err, "no kennembed bundle is available for freebsd/amd64")
}

type errorTransport struct {
	calls int
	err   error
}

func (t *errorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.calls++
	return nil, t.err
}
