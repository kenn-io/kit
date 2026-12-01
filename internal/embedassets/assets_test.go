package embedassets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	a := Asset{"model", server.URL, hex.EncodeToString(digest[:]), int64(len(data))}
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
	for _, tc := range []struct {
		name, body string
		size       int64
	}{
		{"digest mismatch", "wrong", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "model")
			calls := 0
			require.NoError(t, os.WriteFile(path, []byte("old corrupt cache"), 0o600))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls++; _, _ = w.Write([]byte(tc.body)) }))
			defer server.Close()
			a := Asset{"model", server.URL, hex.EncodeToString(digest[:]), tc.size}
			require.Error(t, CacheAsset(t.Context(), server.Client(), dir, a))
			assert.Equal(t, 1, calls)
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "old corrupt cache", string(got))
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Len(t, entries, 1)
		})
	}
}

func TestDownloadAssetRetries(t *testing.T) {
	data := []byte("a complete model")
	digest := sha256.Sum256(data)
	for _, tc := range []struct {
		name      string
		statuses  []int
		wantCalls int
		wantError string
	}{
		{"interrupted then unavailable", []int{0, 503, 200}, 3, ""},
		{"missing", []int{404}, 1, "model: HTTP 404 Not Found"},
		{"exhausted", []int{503, 503, 503, 503}, 4, "gave up after 4 tries"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					status := tc.statuses[calls]
					calls++
					if status == 0 {
						w.Header().Set("Content-Length", strconv.Itoa(len(data)))
						_, _ = w.Write(data[:2*len(data)/3])
						return
					}
					w.WriteHeader(status)
					if status == 200 {
						_, _ = w.Write(data)
					}
				}))
				dir := t.TempDir()
				var progress bytes.Buffer
				err := DownloadAsset(t.Context(), server.Client(), dir, Asset{"model", server.URL, hex.EncodeToString(digest[:]), int64(len(data))}, &progress)
				if tc.wantError != "" {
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

func TestDownloadAssetCancelDuringRetryWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		done := make(chan error, 1)
		dir := t.TempDir()
		go func() { done <- DownloadAsset(ctx, server.Client(), dir, Asset{Name: "model", URL: server.URL}, nil) }()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
		assert.Equal(t, 1, calls)
		assert.Zero(t, time.Since(start))
	})
}

func TestVerifyStopsAfterSizeLimit(t *testing.T) {
	reader := strings.NewReader("valid trailing")
	digest := sha256.Sum256([]byte("vali"))
	require.Error(t, verify(reader, io.Discard, Asset{Size: 4, Digest: hex.EncodeToString(digest[:])}))
	assert.Equal(t, 9, reader.Len())
}

func TestCacheInterrupted(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("partial"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		// Abort so a completed partial response cannot race with cancellation.
		panic(http.ErrAbortHandler)
	}))
	defer func() { cancel(); server.CloseClientConnections(); server.Close() }()
	dir := t.TempDir()
	a := Asset{"model", server.URL, "unused", 100}
	done := make(chan error, 1)
	go func() { done <- CacheAsset(ctx, server.Client(), dir, a) }()
	require.Eventually(t, func() bool {
		entries, err := os.ReadDir(dir)
		return err == nil && len(entries) == 1 && entries[0].Name() != "model"
	}, 5*time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(5 * time.Second):
		require.FailNow(t, "cancellation did not interrupt the download")
	}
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
	assets := ModelAssets()
	require.Len(t, assets, 2)
	assert.Equal(t, "https://huggingface.co/nomic-ai/nomic-embed-text-v1.5/resolve/"+revision+"/onnx/model_fp16.onnx", assets[0].URL)
	assert.Equal(t, "https://huggingface.co/nomic-ai/nomic-embed-text-v1.5/resolve/"+revision+"/tokenizer.json", assets[1].URL)

	previous := modelAssets
	digest := sha256.Sum256([]byte("valid"))
	modelAssets = []Asset{{Name: "model.onnx", Digest: hex.EncodeToString(digest[:]), Size: 5}}
	t.Cleanup(func() { modelAssets = previous })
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
	require.NoError(t, err)
	assert.Equal(t, dir, loaded)
}

func TestDownloadRetryAfter(t *testing.T) {
	for _, tt := range []struct {
		name      string
		header    func(time.Time) string
		date      func(time.Time) string
		noDate    bool
		wantError string
		wait      time.Duration
		calls     int
	}{
		{name: "121 seconds", header: func(time.Time) string { return "121" }, wantError: "server asked to wait 121 seconds", calls: 1},
		{name: "120 seconds", header: func(time.Time) string { return "120" }, wait: 120 * time.Second, calls: 2},
		{name: "date", noDate: true, header: func(now time.Time) string { return now.Add(5 * time.Second).UTC().Format(http.TimeFormat) }, wait: 5 * time.Second, calls: 2},
		{name: "past date", header: func(now time.Time) string { return now.Add(-time.Minute).UTC().Format(http.TimeFormat) }, calls: 2},
		{name: "invalid", header: func(time.Time) string { return "invalid" }, calls: 2},
		{name: "server clock skew", header: func(now time.Time) string { return now.Add(time.Hour + 5*time.Second).UTC().Format(http.TimeFormat) }, date: func(now time.Time) string { return now.Add(time.Hour).UTC().Format(http.TimeFormat) }, wait: 5 * time.Second, calls: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				calls := 0
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls++
					if calls == 1 {
						w.Header().Set("Retry-After", tt.header(start))
						if tt.noDate {
							w.Header()["Date"] = nil
						} else if tt.date != nil {
							w.Header().Set("Date", tt.date(start))
						}
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					_, _ = w.Write([]byte("model"))
				}))
				sum := sha256.Sum256([]byte("model"))
				err := DownloadAsset(t.Context(), server.Client(), t.TempDir(), Asset{Name: "model", URL: server.URL, Size: 5, Digest: hex.EncodeToString(sum[:])}, nil)
				if tt.wantError != "" {
					require.ErrorContains(t, err, tt.wantError)
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, tt.calls, calls)
				if tt.calls == 2 {
					assert.Positive(t, time.Since(start))
				}
				assert.GreaterOrEqual(t, time.Since(start), tt.wait)
			})
		})
	}
}

type errorTransport struct {
	calls int
	err   error
}

func (t *errorTransport) RoundTrip(*http.Request) (*http.Response, error) {
	t.calls++
	return nil, t.err
}

func TestDownloadTransportErrorFailsOnce(t *testing.T) {
	transport := &errorTransport{err: &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}}
	err := DownloadAsset(t.Context(), &http.Client{Transport: transport}, t.TempDir(), Asset{Name: "model", URL: "https://example.invalid"}, nil)
	require.ErrorIs(t, err, transport.err)
	assert.Equal(t, 1, transport.calls)
}

func TestDownloadRetriesConnectionFailure(t *testing.T) {
	for _, failure := range []error{syscall.ECONNRESET, io.EOF, io.ErrUnexpectedEOF, os.ErrDeadlineExceeded} {
		t.Run(failure.Error(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				transport := &errorTransport{err: &net.OpError{Op: "read", Err: failure}}
				err := DownloadAsset(t.Context(), &http.Client{Transport: transport}, t.TempDir(), Asset{Name: "model", URL: "https://example.invalid"}, nil)
				require.ErrorIs(t, err, failure)
				assert.Equal(t, 4, transport.calls)
				assert.ErrorContains(t, err, "gave up after 4 tries")
			})
		})
	}
}

func TestDownloadRetriesShortResponse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		data := []byte("complete model")
		sum := sha256.Sum256(data)
		calls := 0
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			if calls == 1 {
				_, _ = w.Write(data[:4])
				return
			}
			_, _ = w.Write(data)
		}))
		dir := t.TempDir()
		err := DownloadAsset(t.Context(), server.Client(), dir, Asset{Name: "model", URL: server.URL, Size: int64(len(data)), Digest: hex.EncodeToString(sum[:])}, nil)
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join(dir, "model"))
		require.NoError(t, err)
		assert.Equal(t, data, got)
		assert.Equal(t, 2, calls)
	})
}

func TestDownloadHonorsResolverReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		calls := 0
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			if calls == 1 {
				w.Header().Set("RateLimit", `"resolvers";r=0;t=30`)
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			_, _ = w.Write([]byte("model"))
		}))
		sum := sha256.Sum256([]byte("model"))
		err := DownloadAsset(t.Context(), server.Client(), t.TempDir(), Asset{Name: "model", URL: server.URL, Size: 5, Digest: hex.EncodeToString(sum[:])}, nil)
		require.NoError(t, err)
		assert.Equal(t, 2, calls)
		assert.GreaterOrEqual(t, time.Since(start), 30*time.Second)
	})
}

func TestResolverResetLimits(t *testing.T) {
	for _, tc := range []struct {
		name, limit, retryAfter, wantError string
		wait                               time.Duration
		calls                              int
	}{
		{"over cap", `"resolvers";r=0;t=121`, "", "server asked to wait 121 seconds", 0, 1},
		{"other limit", `"api";r=0;t=30`, "", "", 0, 2},
		{"remaining", `"resolvers";r=1;t=30`, "", "", 0, 2},
		{"longer retry after", `"resolvers";r=0;t=5`, "30", "", 30 * time.Second, 2},
		{"longer reset", `"api";r=0;t=60, "resolvers";t=30;r=0`, "5", "", 30 * time.Second, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				calls := 0
				server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					calls++
					if calls == 1 {
						w.Header().Set("RateLimit", tc.limit)
						w.Header().Set("Retry-After", tc.retryAfter)
						w.WriteHeader(http.StatusTooManyRequests)
						return
					}
					_, _ = w.Write([]byte("model"))
				}))
				sum := sha256.Sum256([]byte("model"))
				err := DownloadAsset(t.Context(), server.Client(), t.TempDir(), Asset{Name: "model", URL: server.URL, Size: 5, Digest: hex.EncodeToString(sum[:])}, nil)
				if tc.wantError != "" {
					require.ErrorContains(t, err, tc.wantError)
				} else {
					require.NoError(t, err)
				}
				assert.Equal(t, tc.calls, calls)
				assert.GreaterOrEqual(t, time.Since(start), tc.wait)
				if tc.wait == 0 {
					assert.Less(t, time.Since(start), 2*time.Second)
				}
			})
		})
	}
}
