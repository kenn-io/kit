package embedlocal

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/embedlocal/embedassets"
)

// modelFixture spans several network reads so progress arrives within a file.
var modelFixture = bytes.Repeat([]byte("model fixture "), 5000)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func pinnedNativeFiles(t *testing.T) []string {
	t.Helper()
	files, err := embedassets.CurrentBundleNativeFiles()
	require.NoError(t, err)
	return files
}

func testModelDir(dir string) string {
	return filepath.Join(dir, "models")
}

func bundleSize(t *testing.T, resolve func() (embedassets.Bundle, error)) int64 {
	t.Helper()
	bundle, err := resolve()
	require.NoError(t, err)
	return bundle.Asset.Size
}

func installFixture(t *testing.T, mode string, cancel context.CancelFunc) (*http.Client, func() (embedassets.Bundle, error), []embedassets.Asset, *sync.Map, func()) {
	t.Helper()
	var archive bytes.Buffer
	nativeFiles := pinnedNativeFiles(t)
	// This fixture also stands in for a cached multi-model server after
	// tests move it out of the pinned directory.
	for _, name := range embedassets.NativeFiles() {
		if !slices.Contains(nativeFiles, name) {
			nativeFiles = append(nativeFiles, name)
		}
	}
	names := append(slices.Clone(nativeFiles), embedassets.ExecutableName())
	suffix := ".tar.gz"
	if runtime.GOOS == "windows" {
		suffix = ".zip"
		writer := zip.NewWriter(&archive)
		for _, name := range names {
			out, err := writer.Create(name)
			require.NoError(t, err)
			_, err = out.Write([]byte("fixture"))
			require.NoError(t, err)
		}
		require.NoError(t, writer.Close())
	} else {
		compressor := gzip.NewWriter(&archive)
		writer := tar.NewWriter(compressor)
		for _, name := range names {
			require.NoError(t, writer.WriteHeader(&tar.Header{Name: name, Size: 7, Mode: 0o755}))
			_, err := writer.Write([]byte("fixture"))
			require.NoError(t, err)
		}
		require.NoError(t, writer.Close())
		require.NoError(t, compressor.Close())
	}
	name := "kennembed_" + strings.TrimPrefix(embedassets.BundleTag, "v") + "_" + runtime.GOOS + "_" + runtime.GOARCH + suffix
	digest := sha256.Sum256(archive.Bytes())
	calls := new(sync.Map)
	var interrupted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		count, _ := calls.LoadOrStore(req.URL.Path, new(atomic.Int64))
		count.(*atomic.Int64).Add(1)
		switch req.URL.Path {
		case "/archive":
			if mode == "no archive" && requestCount(calls, "/archive") > 1 {
				http.NotFound(w, req)
				return
			}
			if mode == "partial archive" && requestCount(calls, "/archive") > 1 {
				_, _ = w.Write(archive.Bytes()[:archive.Len()/2])
				return
			}
			if mode == "corrupt archive" {
				corrupt := bytes.Clone(archive.Bytes())
				corrupt[len(corrupt)-1] ^= 0xff
				_, _ = w.Write(corrupt)
				return
			}
			_, _ = w.Write(archive.Bytes())
		case "/model.onnx", "/tokenizer.json", "/model.gguf", "/glintr100.onnx", "/yunet.onnx":
			if (req.URL.Path == "/tokenizer.json" && mode == "canceled" || req.URL.Path == "/model.gguf" && mode == "canceled optional") && !interrupted.Swap(true) {
				cancel()
				<-req.Context().Done()
				// Abort so a successful empty response cannot race with cancellation.
				panic(http.ErrAbortHandler)
			}
			_, _ = w.Write(modelFixture)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(server.Close)
	transport := server.Client().Transport.(*http.Transport).Clone()
	t.Cleanup(transport.CloseIdleConnections)
	bundle := func() (embedassets.Bundle, error) {
		return embedassets.Bundle{
			Asset: embedassets.Asset{
				Name:   name,
				URL:    server.URL + "/archive",
				Digest: hex.EncodeToString(digest[:]),
				Size:   int64(archive.Len()),
			},
			NativeFiles: slices.Clone(nativeFiles),
		}, nil
	}
	sum := sha256.Sum256(modelFixture)
	var assets []embedassets.Asset
	modelNames := []string{"model.onnx", "tokenizer.json"}
	if mode == "faces" {
		modelNames = []string{"glintr100.onnx", "yunet.onnx"}
	}
	for _, name := range modelNames {
		assets = append(assets, embedassets.Asset{Name: name, URL: server.URL + "/" + name, Digest: hex.EncodeToString(sum[:]), Size: int64(len(modelFixture))})
	}
	return &http.Client{Transport: transport}, bundle, assets, calls, server.Close
}

func requestCount(calls *sync.Map, path string) int64 {
	value, ok := calls.Load(path)
	if !ok {
		return 0
	}
	return value.(*atomic.Int64).Load()
}

func TestInstallConcurrentCallers(t *testing.T) {
	client, bundle, assets, _, _ := installFixture(t, "", nil)
	var confirmations atomic.Int64
	opts := InstallOptions{DataDir: t.TempDir(), Confirm: func(context.Context, int64) (bool, error) { confirmations.Add(1); return true, nil }}
	var wg sync.WaitGroup
	results, errs := make([]Installation, 2), make([]error, 2)
	for i := range results {
		wg.Go(func() { results[i], errs[i] = install(t.Context(), opts, client, bundle, assets) })
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	require.Equal(t, results[0], results[1])
	assert.Equal(t, int64(1), confirmations.Load())
}

func TestCheckBundle(t *testing.T) {
	for _, damage := range []string{"missing runtime", "empty executable", "execute permission"} {
		t.Run(damage, func(t *testing.T) {
			dir := t.TempDir()
			nativeFiles := pinnedNativeFiles(t)
			for _, name := range append(slices.Clone(nativeFiles), embedassets.ExecutableName()) {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o755))
			}
			switch damage {
			case "missing runtime":
				require.NoError(t, os.Remove(filepath.Join(dir, nativeFiles[0])))
			case "empty executable":
				require.NoError(t, os.Truncate(filepath.Join(dir, embedassets.ExecutableName()), 0))
			case "execute permission":
				if runtime.GOOS == "windows" {
					t.Skip("Unix execute permissions")
				}
				require.NoError(t, os.Chmod(filepath.Join(dir, embedassets.ExecutableName()), 0o600))
			}
			require.Error(t, checkBundle(dir))
		})
	}
}

func TestInstallRepairsSharedCopy(t *testing.T) {
	for _, repair := range []string{"missing runtime", "model only", "offline"} {
		t.Run(repair, func(t *testing.T) {
			client, bundle, assets, calls, closeServer := installFixture(t, "", nil)
			var confirmations atomic.Int64
			opts := InstallOptions{DataDir: t.TempDir(), Confirm: func(context.Context, int64) (bool, error) { confirmations.Add(1); return true, nil }}
			result, err := install(t.Context(), opts, client, bundle, assets)
			require.NoError(t, err)
			before := requestCount(calls, "/archive")
			switch repair {
			case "missing runtime":
				require.NoError(t, os.Remove(filepath.Join(filepath.Dir(result.Executable), pinnedNativeFiles(t)[0])))
			case "model only":
				require.NoError(t, os.Remove(filepath.Join(testModelDir(opts.DataDir), "tokenizer.json")))
			case "offline":
				closeServer()
			}
			opts.Confirm = func(_ context.Context, size int64) (bool, error) {
				confirmations.Add(1)
				if repair == "offline" {
					require.FailNow(t, "offline reuse asked for confirmation")
				}
				if repair == "model only" {
					assert.Equal(t, int64(70_000), size)
					assert.Equal(t, int64(1), requestCount(calls, "/tokenizer.json"))
				} else {
					assert.Equal(t, bundleSize(t, bundle), size)
				}
				return true, nil
			}
			again, err := install(t.Context(), opts, client, bundle, assets)
			require.NoError(t, err)
			assert.Equal(t, result, again)
			require.NoError(t, checkBundle(filepath.Dir(again.Executable)))
			expectedConfirmations := int64(2)
			if repair == "offline" {
				expectedConfirmations = 1
			}
			assert.Equal(t, expectedConfirmations, confirmations.Load())
			if repair == "model only" {
				assert.Equal(t, before, requestCount(calls, "/archive"))
				assert.FileExists(t, filepath.Join(testModelDir(opts.DataDir), "tokenizer.json"))
				assert.Equal(t, int64(2), requestCount(calls, "/tokenizer.json"))
			}
			if repair == "missing runtime" {
				assert.Equal(t, before+1, requestCount(calls, "/archive"))
			}
		})
	}
}

func TestInstallConsentAndFailures(t *testing.T) {
	for _, mode := range []string{"missing confirmation", "declined"} {
		t.Run(mode, func(t *testing.T) {
			client, bundle, assets, calls, _ := installFixture(t, mode, nil)
			opts := InstallOptions{DataDir: t.TempDir()}
			if mode == "declined" {
				opts.Confirm = func(_ context.Context, size int64) (bool, error) {
					assert.Equal(t, bundleSize(t, bundle)+140_000, size)
					return false, nil
				}
			}
			_, err := install(t.Context(), opts, client, bundle, assets)
			require.Error(t, err)
			assert.NoDirExists(t, filepath.Join(opts.DataDir, "bin", embedassets.BundleTag))
			calls.Range(func(_, value any) bool { assert.Zero(t, value.(*atomic.Int64).Load()); return true })
		})
	}
}

func TestInstallOptionalModelFile(t *testing.T) {
	for _, tc := range []struct {
		name    string
		confirm func(context.Context, int64) (bool, error)
		// unavailable makes the optional download fail.
		unavailable bool
		downloaded  bool
	}{
		{name: "no confirmation"},
		{name: "declined", confirm: func(context.Context, int64) (bool, error) { return false, nil }},
		{name: "confirm error", confirm: func(context.Context, int64) (bool, error) { return false, errors.New("prompt failed") }},
		{name: "download fails", confirm: func(context.Context, int64) (bool, error) { return true, nil }, unavailable: true},
		{name: "approved", confirm: func(context.Context, int64) (bool, error) { return true, nil }, downloaded: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, bundle, assets, calls, _ := installFixture(t, "", nil)
			opts := InstallOptions{DataDir: t.TempDir(), Confirm: func(context.Context, int64) (bool, error) { return true, nil }}
			installed, err := install(t.Context(), opts, client, bundle, assets)
			require.NoError(t, err)
			optional := assets[0]
			optional.Name, optional.Optional = "model.gguf", true
			optional.URL = strings.TrimSuffix(optional.URL, "/"+assets[0].Name) + "/model.gguf"
			if tc.unavailable {
				optional.URL += ".missing"
			}
			var asked int64
			var reports [][2]int64
			opts.Progress = func(done, total int64) { reports = append(reports, [2]int64{done, total}) }
			opts.Confirm = nil
			if tc.confirm != nil {
				opts.Confirm = func(ctx context.Context, size int64) (bool, error) {
					asked = size
					return tc.confirm(ctx, size)
				}
			}
			got, err := install(t.Context(), opts, client, bundle, append(assets, optional))
			require.NoError(t, err, "required files and the bundle are complete")
			assert.Equal(t, installed, got)
			if tc.confirm != nil {
				assert.Equal(t, optional.Size, asked)
			}
			path := filepath.Join(testModelDir(opts.DataDir), "model.gguf")
			if len(reports) > 0 {
				last := reports[len(reports)-1]
				assert.Equal(t, last[0], last[1], "progress ends complete: %v", reports)
			}
			if tc.downloaded {
				assert.FileExists(t, path)
				assert.Equal(t, int64(1), requestCount(calls, "/model.gguf"))
			} else {
				assert.NoFileExists(t, path)
			}
		})
	}
}

func TestInstallOptionalModelEdgeCases(t *testing.T) {
	t.Run("fresh install keeps required files when optional fails", func(t *testing.T) {
		client, bundle, assets, _, _ := installFixture(t, "", nil)
		optional := assets[0]
		optional.Name, optional.Optional = "model.gguf", true
		optional.URL = strings.TrimSuffix(optional.URL, "/"+assets[0].Name) + "/model.gguf.missing"
		// Put the optional asset first to prove Install orders required files first.
		all := append([]embedassets.Asset{optional}, assets...)
		var reports [][2]int64
		opts := InstallOptions{
			DataDir:  t.TempDir(),
			Confirm:  func(context.Context, int64) (bool, error) { return true, nil },
			Progress: func(done, total int64) { reports = append(reports, [2]int64{done, total}) },
		}
		got, err := install(t.Context(), opts, client, bundle, all)
		require.NoError(t, err)
		require.NoError(t, checkBundle(filepath.Dir(got.Executable)))
		modelDir := testModelDir(opts.DataDir)
		assert.FileExists(t, filepath.Join(modelDir, "model.onnx"))
		assert.FileExists(t, filepath.Join(modelDir, "tokenizer.json"))
		assert.NoFileExists(t, filepath.Join(modelDir, "model.gguf"))
		require.NotEmpty(t, reports)
		last := reports[len(reports)-1]
		assert.Positive(t, last[0])
		assert.Equal(t, last[0], last[1], "progress drops abandoned optional bytes: %v", reports)
		assert.Less(t, last[1], reports[0][1], "final total excludes the failed optional file")
	})

	t.Run("required failure skips optional download", func(t *testing.T) {
		client, bundle, assets, calls, _ := installFixture(t, "", nil)
		optional := assets[0]
		optional.Name, optional.Optional = "model.gguf", true
		optional.URL = strings.TrimSuffix(optional.URL, "/"+assets[0].Name) + "/model.gguf"
		assets[0].URL += ".missing"
		all := append([]embedassets.Asset{optional}, assets...)
		opts := InstallOptions{
			DataDir: t.TempDir(),
			Confirm: func(context.Context, int64) (bool, error) { return true, nil },
		}
		_, err := install(t.Context(), opts, client, bundle, all)
		require.ErrorContains(t, err, "model.onnx")
		assert.Zero(t, requestCount(calls, "/model.gguf"), "required files must download before optional ones")
	})

	t.Run("canceled during optional download returns error", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		client, bundle, assets, _, _ := installFixture(t, "canceled optional", cancel)
		opts := InstallOptions{
			DataDir: t.TempDir(),
			Confirm: func(context.Context, int64) (bool, error) { return true, nil },
		}
		_, err := install(t.Context(), opts, client, bundle, assets)
		require.NoError(t, err)
		optional := assets[0]
		optional.Name, optional.Optional = "model.gguf", true
		optional.URL = strings.TrimSuffix(optional.URL, "/"+assets[0].Name) + "/model.gguf"
		_, err = install(ctx, opts, client, bundle, append(assets, optional))
		require.ErrorIs(t, err, context.Canceled)
		assert.NoFileExists(t, filepath.Join(testModelDir(opts.DataDir), "model.gguf"))
	})
}

func TestInstallCanceledDownloads(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client, bundle, assets, calls, _ := installFixture(t, "canceled", cancel)
	opts := InstallOptions{DataDir: t.TempDir(), Confirm: func(context.Context, int64) (bool, error) { return true, nil }}
	stale := filepath.Join(opts.DataDir, ".install-interrupted")
	require.NoError(t, os.Mkdir(stale, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(stale, "partial"), []byte("partial"), 0o600))
	_, err := install(ctx, opts, client, bundle, assets)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, checkBundle(filepath.Join(opts.DataDir, "bin", embedassets.BundleTag)))
	leftovers, err := filepath.Glob(filepath.Join(opts.DataDir, ".install-*"))
	require.NoError(t, err)
	assert.Empty(t, leftovers)
	_, err = install(t.Context(), opts, client, bundle, assets)
	require.NoError(t, err)
	assert.Equal(t, int64(1), requestCount(calls, "/model.onnx"))
}

func TestInstallReportsProgress(t *testing.T) {
	for _, kind := range []string{"fresh", "model only"} {
		t.Run(kind, func(t *testing.T) {
			client, bundle, assets, _, _ := installFixture(t, "", nil)
			opts := InstallOptions{DataDir: t.TempDir(), Confirm: func(context.Context, int64) (bool, error) { return true, nil }}
			if kind == "model only" {
				_, err := install(t.Context(), opts, client, bundle, assets)
				require.NoError(t, err)
				require.NoError(t, os.Remove(filepath.Join(testModelDir(opts.DataDir), "tokenizer.json")))
			}
			type update struct{ downloaded, total int64 }
			var updates []update
			opts.Progress = func(downloaded, total int64) { updates = append(updates, update{downloaded, total}) }
			_, err := install(t.Context(), opts, client, bundle, assets)
			require.NoError(t, err)

			require.NotEmpty(t, updates)
			total := updates[0].total
			assert.Equal(t, update{0, total}, updates[0])
			assert.Equal(t, update{total, total}, updates[len(updates)-1], "the total must equal the bytes downloaded, so it uses the release size of the bundle")
			if kind == "model only" {
				assert.Equal(t, int64(70_000), total)
			} else {
				assert.Greater(t, total, int64(140_000), "a fresh install counts the bundle")
			}
			for i := 1; i < len(updates); i++ {
				assert.Equal(t, total, updates[i].total)
				assert.Greater(t, updates[i].downloaded, updates[i-1].downloaded)
			}
			assert.True(t, slices.ContainsFunc(updates, func(u update) bool { return u.downloaded > total-70_000 && u.downloaded < total }),
				"progress must arrive while the last file downloads, not only when it finishes")
		})
	}
}

func TestInstallFaceSelection(t *testing.T) {
	client, bundle, assets, _, _ := installFixture(t, "faces", nil)
	opts := InstallOptions{DataDir: t.TempDir(), Model: FaceModel, Confirm: func(context.Context, int64) (bool, error) { return true, nil }}
	_, err := install(t.Context(), opts, client, bundle, assets)
	require.NoError(t, err)
	faceDir, _, err := embedassets.SelectedModel(opts.DataDir, FaceModel)
	require.NoError(t, err)
	entries, err := os.ReadDir(faceDir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.Equal(t, []string{"glintr100.onnx", "yunet.onnx"}, names)
	assert.NoDirExists(t, testModelDir(opts.DataDir))
}

func TestInstallFaceConsentSize(t *testing.T) {
	_, assets, err := embedassets.SelectedModel(t.TempDir(), FaceModel)
	require.NoError(t, err)
	var expected int64
	for _, asset := range assets {
		expected += asset.Size
	}
	_, err = Install(t.Context(), InstallOptions{DataDir: t.TempDir(), Model: FaceModel, Confirm: func(_ context.Context, size int64) (bool, error) {
		assert.Equal(t, expected+bundleSize(t, embedassets.CurrentBundle), size)
		return false, nil
	}})
	require.ErrorContains(t, err, "declined")
}

func TestInstallReusesNewestTextBundle(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
		versions   []string
		broken     bool
		wantError  bool
	}{
		{name: "newest", versions: []string{"v0.0.1", "v0.0.2"}},
		{name: "numeric order", versions: []string{"v0.9.0", "v0.10.0"}},
		{name: "current broken", versions: []string{"v0.0.1", embedassets.BundleTag}, broken: true, wantError: true},
		{name: "faces require current", mode: "faces", versions: []string{"v0.0.1", "v0.0.2"}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, bundle, assets, calls, closeServer := installFixture(t, tc.mode, nil)
			opts := InstallOptions{DataDir: t.TempDir(), Confirm: func(context.Context, int64) (bool, error) { return true, nil }}
			if tc.mode == "faces" {
				opts.Model = FaceModel
			}
			current, err := install(t.Context(), opts, client, bundle, assets)
			require.NoError(t, err)
			require.NoError(t, os.Rename(filepath.Dir(current.Executable), filepath.Join(opts.DataDir, "bin", tc.versions[0])))
			bundleDir := filepath.Join(opts.DataDir, "bin", tc.versions[1])
			require.NoError(t, os.MkdirAll(bundleDir, 0o700))
			nativeFiles := embedassets.NativeFiles()
			for _, name := range append(slices.Clone(nativeFiles), embedassets.ExecutableName()) {
				if tc.broken && name == nativeFiles[0] {
					continue
				}
				require.NoError(t, os.WriteFile(filepath.Join(bundleDir, name), []byte("fixture"), 0o755))
			}
			closeServer()
			opts.Confirm = nil
			reused, err := install(t.Context(), opts, client, bundle, assets)
			if tc.wantError {
				require.ErrorContains(t, err, "provide Confirm")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(bundleDir, embedassets.ExecutableName()), reused.Executable)
			assert.Equal(t, int64(1), requestCount(calls, "/archive"))
		})
	}
}

func TestInstallUpgradesOlderBundle(t *testing.T) {
	for _, tc := range []struct {
		name, mode string
	}{
		{name: "approved"},
		{name: "nil confirm"},
		{name: "declined"},
		{name: "confirm error"},
		{name: "offline"},
		{name: "archive fails", mode: "no archive"},
		{name: "symlinked model"},
		{name: "newer bundle"},
		{name: "older and newer bundles"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, bundle, assets, calls, closeServer := installFixture(t, tc.mode, nil)
			opts := InstallOptions{DataDir: t.TempDir(), Confirm: func(context.Context, int64) (bool, error) { return true, nil }}
			current, err := install(t.Context(), opts, client, bundle, assets)
			require.NoError(t, err)
			version := "v0.0.2"
			if tc.name == "newer bundle" {
				version = "v9.0.0"
			}
			older := filepath.Join(opts.DataDir, "bin", version)
			require.NoError(t, os.Rename(filepath.Dir(current.Executable), older))
			if tc.name == "older and newer bundles" {
				newer := filepath.Join(opts.DataDir, "bin", "v9.0.0")
				require.NoError(t, os.MkdirAll(newer, 0o700))
				for _, name := range append(embedassets.NativeFiles(), embedassets.ExecutableName()) {
					require.NoError(t, os.WriteFile(filepath.Join(newer, name), []byte("fixture"), 0o755))
				}
			}
			if tc.name == "symlinked model" {
				modelDir := testModelDir(opts.DataDir)
				actual := modelDir + "-actual"
				require.NoError(t, os.Rename(modelDir, actual))
				if err := os.Symlink(actual, modelDir); err != nil && runtime.GOOS == "windows" {
					t.Skipf("symlink unavailable: %v", err)
				} else {
					require.NoError(t, err)
				}
			}
			var confirmed int64
			opts.Confirm = func(_ context.Context, size int64) (bool, error) {
				confirmed = size
				switch tc.name {
				case "newer bundle":
					assert.Fail(t, "unexpected confirmation")
					return true, nil
				case "declined":
					return false, nil
				case "confirm error":
					return false, errors.New("approval required")
				default:
					return true, nil
				}
			}
			if tc.name == "nil confirm" {
				opts.Confirm = nil
			}
			if tc.name == "offline" {
				closeServer()
			}
			var progressCalls int
			if tc.name == "archive fails" {
				opts.Progress = func(_, total int64) {
					progressCalls++
					assert.Positive(t, total)
				}
			}
			got, err := install(t.Context(), opts, client, bundle, assets)
			require.NoError(t, err)
			if tc.name == "archive fails" {
				assert.Positive(t, progressCalls)
			}
			if tc.name == "approved" || tc.name == "symlinked model" || tc.name == "older and newer bundles" {
				assert.Equal(t, current.Executable, got.Executable)
				assert.Equal(t, int64(2), requestCount(calls, "/archive"))
			} else {
				assert.Equal(t, filepath.Join(older, embedassets.ExecutableName()), got.Executable)
				_, err := os.Stat(filepath.Dir(current.Executable))
				require.ErrorIs(t, err, os.ErrNotExist)
			}
			if opts.Confirm != nil && tc.name != "newer bundle" {
				assert.Equal(t, bundleSize(t, bundle), confirmed)
			}
			assert.NoError(t, checkBundle(older))
			assert.Equal(t, int64(1), requestCount(calls, "/model.onnx"))
			assert.Equal(t, int64(1), requestCount(calls, "/tokenizer.json"))
			if tc.name == "nil confirm" || tc.name == "declined" || tc.name == "confirm error" || tc.name == "newer bundle" {
				assert.Equal(t, int64(1), requestCount(calls, "/archive"))
			}
			stages, err := filepath.Glob(filepath.Join(opts.DataDir, ".install-*"))
			require.NoError(t, err)
			assert.Empty(t, stages)
		})
	}
}

func TestInstallUpgradeFailureReportsProgress(t *testing.T) {
	client, bundle, assets, _, _ := installFixture(t, "partial archive", nil)
	opts := InstallOptions{DataDir: t.TempDir(), Confirm: func(context.Context, int64) (bool, error) { return true, nil }}
	current, err := install(t.Context(), opts, client, bundle, assets)
	require.NoError(t, err)
	older := filepath.Join(opts.DataDir, "bin", "v0.0.2")
	require.NoError(t, os.Rename(filepath.Dir(current.Executable), older))
	modelDir := testModelDir(opts.DataDir)
	require.NoError(t, os.Remove(filepath.Join(modelDir, assets[0].Name)))
	type update struct{ downloaded, total int64 }
	var updates []update
	opts.Progress = func(downloaded, total int64) { updates = append(updates, update{downloaded, total}) }
	got, err := install(t.Context(), opts, client, bundle, assets)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(older, embedassets.ExecutableName()), got.Executable)
	require.NotEmpty(t, updates)
	for _, u := range updates {
		assert.Positive(t, u.total)
	}
	require.GreaterOrEqual(t, len(updates), 3)
	revised := slices.IndexFunc(updates, func(u update) bool { return u.total != updates[0].total })
	require.Positive(t, revised)
	assert.Positive(t, updates[revised].downloaded)
	assert.Equal(t, updates[revised].downloaded+assets[0].Size, updates[revised].total)
	assert.Equal(t, updates[revised-1].downloaded, updates[revised].downloaded)
	assert.Equal(t, updates[revised].total, updates[len(updates)-1].downloaded)
	assert.Equal(t, updates[revised].total, updates[len(updates)-1].total)
}

func TestInstallUsesPinnedBundleDirectly(t *testing.T) {
	want, err := embedassets.CurrentBundleAsset()
	require.NoError(t, err)
	var requested []string
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			requested = append(requested, req.URL.String())
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Status:     "404 Not Found",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("")),
				Request:    req,
			}, nil
		}),
	}
	opts := InstallOptions{
		DataDir: t.TempDir(),
		Confirm: func(context.Context, int64) (bool, error) { return true, nil },
	}
	_, err = install(t.Context(), opts, client, nil, nil)
	require.ErrorContains(t, err, want.Name)
	assert.Equal(t, []string{want.URL}, requested)
}

func TestInstallRejectsBundleDigestMismatch(t *testing.T) {
	client, bundle, assets, _, _ := installFixture(t, "corrupt archive", nil)
	opts := InstallOptions{
		DataDir: t.TempDir(),
		Confirm: func(context.Context, int64) (bool, error) { return true, nil },
	}
	_, err := install(t.Context(), opts, client, bundle, assets)
	require.ErrorContains(t, err, "SHA-256 mismatch")
	assert.NoDirExists(t, filepath.Join(opts.DataDir, "bin", embedassets.BundleTag))
}

func TestInstallRejectsUnsupportedPlatform(t *testing.T) {
	client := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			require.FailNow(t, "unsupported platform must not make HTTP requests")
			return nil, nil
		}),
	}
	opts := InstallOptions{
		DataDir: t.TempDir(),
		Confirm: func(context.Context, int64) (bool, error) {
			require.FailNow(t, "unsupported platform must not ask for confirmation")
			return false, nil
		},
	}
	_, err := install(t.Context(), opts, client, func() (embedassets.Bundle, error) {
		return embedassets.PinnedBundle("plan9", "amd64")
	}, nil)
	require.ErrorContains(t, err, "plan9/amd64")
}

func TestInstallRejectsIntelMacWithoutBundle(t *testing.T) {
	client := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			require.FailNow(t, "unsupported Intel Mac must not make HTTP requests")
			return nil, nil
		}),
	}
	opts := InstallOptions{
		DataDir: t.TempDir(),
		Confirm: func(context.Context, int64) (bool, error) {
			require.FailNow(t, "unsupported Intel Mac must not ask for confirmation")
			return false, nil
		},
	}
	bundlesWithoutIntelMac := map[embedassets.BundlePlatform]embedassets.Bundle{
		{GOOS: "darwin", GOARCH: "arm64"}: {
			Asset:       embedassets.Asset{Name: "kennembed_next_darwin_arm64.tar.gz", Digest: strings.Repeat("a", 64), Size: 100},
			NativeFiles: []string{"libonnxruntime.1.32.0.dylib"},
		},
	}
	_, err := install(t.Context(), opts, client, func() (embedassets.Bundle, error) {
		return embedassets.PinnedBundleFrom(bundlesWithoutIntelMac, "darwin", "amd64")
	}, nil)
	require.EqualError(t, err, "kennembed does not support Intel Macs")
}

func TestInstallPinnedBundleMetadataAndOfflineReuse(t *testing.T) {
	pinnedMeta, err := embedassets.CurrentBundle()
	require.NoError(t, err)
	require.NotEmpty(t, pinnedMeta.NativeFiles)
	var archive bytes.Buffer
	names := append(slices.Clone(pinnedMeta.NativeFiles), embedassets.ExecutableName())
	suffix := ".tar.gz"
	if runtime.GOOS == "windows" {
		suffix = ".zip"
		writer := zip.NewWriter(&archive)
		for _, name := range names {
			out, err := writer.Create(name)
			require.NoError(t, err)
			_, err = out.Write([]byte("fixture"))
			require.NoError(t, err)
		}
		require.NoError(t, writer.Close())
	} else {
		compressor := gzip.NewWriter(&archive)
		writer := tar.NewWriter(compressor)
		for _, name := range names {
			require.NoError(t, writer.WriteHeader(&tar.Header{Name: name, Size: 7, Mode: 0o755}))
			_, err := writer.Write([]byte("fixture"))
			require.NoError(t, err)
		}
		require.NoError(t, writer.Close())
		require.NoError(t, compressor.Close())
	}
	sum := sha256.Sum256(archive.Bytes())
	modelSum := sha256.Sum256(modelFixture)
	var archiveHits atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/archive":
			archiveHits.Add(1)
			_, _ = w.Write(archive.Bytes())
		case "/model.onnx", "/tokenizer.json":
			_, _ = w.Write(modelFixture)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	assets := []embedassets.Asset{
		{Name: "model.onnx", URL: server.URL + "/model.onnx", Digest: hex.EncodeToString(modelSum[:]), Size: int64(len(modelFixture))},
		{Name: "tokenizer.json", URL: server.URL + "/tokenizer.json", Digest: hex.EncodeToString(modelSum[:]), Size: int64(len(modelFixture))},
	}
	resolve := func() (embedassets.Bundle, error) {
		return embedassets.Bundle{
			Asset: embedassets.Asset{
				Name:   "kennembed_" + strings.TrimPrefix(embedassets.BundleTag, "v") + "_" + runtime.GOOS + "_" + runtime.GOARCH + suffix,
				URL:    server.URL + "/archive",
				Digest: hex.EncodeToString(sum[:]),
				Size:   int64(archive.Len()),
			},
			NativeFiles: slices.Clone(pinnedMeta.NativeFiles),
		}, nil
	}
	dir := t.TempDir()
	inst, err := install(t.Context(), InstallOptions{
		DataDir: dir,
		Confirm: func(context.Context, int64) (bool, error) { return true, nil },
	}, server.Client(), resolve, assets)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(dir, "bin", embedassets.BundleTag, embedassets.ExecutableName()), inst.Executable)
	assert.Equal(t, int64(1), archiveHits.Load())

	// Offline reuse must succeed without network or confirmation.
	server.Close()
	reused, err := install(t.Context(), InstallOptions{
		DataDir: dir,
		Confirm: func(context.Context, int64) (bool, error) {
			require.FailNow(t, "complete pinned bundle must reuse offline without confirmation")
			return false, nil
		},
	}, server.Client(), resolve, assets)
	require.NoError(t, err)
	assert.Equal(t, inst, reused)

	// A cached multi-model server must include its model resolver.
	newerDir := filepath.Join(dir, "bin", "v9.0.0")
	require.NoError(t, os.MkdirAll(newerDir, 0o700))
	for _, name := range append(embedassets.NativeFiles(), embedassets.ExecutableName()) {
		require.NoError(t, os.WriteFile(filepath.Join(newerDir, name), []byte("fixture"), 0o755))
	}
	require.NoError(t, os.RemoveAll(filepath.Join(dir, "bin", embedassets.BundleTag)))
	opts := InstallOptions{DataDir: dir}
	reusedNewer, err := install(t.Context(), opts, server.Client(), resolve, assets)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(newerDir, embedassets.ExecutableName()), reusedNewer.Executable)

	shim, err := filepath.Glob(filepath.Join(newerDir, "*kennembed-hf.*"))
	require.NoError(t, err)
	require.Len(t, shim, 1)
	require.NoError(t, os.Remove(shim[0]))
	_, err = install(t.Context(), opts, server.Client(), resolve, assets)
	require.ErrorContains(t, err, "provide Confirm")
}

func TestVisionPrefetch(t *testing.T) {
	t.Setenv("LLAMA_ARG_OFFLINE", "")
	assert.Equal(t, VisionModel, prefetchModelRef(InstallOptions{Model: VisionModel}))
	assert.Equal(t, int64(2_279_480_640), prefetchDownloadBytes(VisionModel))
	assert.Empty(t, prefetchModelRef(InstallOptions{Model: VisionModel, SourceDir: t.TempDir()}))
	t.Setenv("LLAMA_ARG_OFFLINE", "1")
	assert.Empty(t, prefetchModelRef(InstallOptions{Model: VisionModel}))
}

func TestInstallVisionNeedsChatBundle(t *testing.T) {
	for _, state := range []string{"clean", "cached"} {
		t.Run(state, func(t *testing.T) {
			dir := t.TempDir()
			if state == "cached" {
				old := filepath.Join(dir, "bin", "v0.3.1")
				require.NoError(t, os.MkdirAll(old, 0o700))
				for _, name := range append(pinnedNativeFiles(t), embedassets.ExecutableName()) {
					if !strings.Contains(name, "mtmd") {
						require.NoError(t, os.WriteFile(filepath.Join(old, name), []byte("fixture"), 0o755))
					}
				}
			}
			status, inspectErr := Inspect(t.Context(), Options{DataDir: dir, Model: VisionModel})
			_, installErr := Install(t.Context(), InstallOptions{DataDir: dir, Model: VisionModel})
			if !slices.ContainsFunc(pinnedNativeFiles(t), func(n string) bool { return strings.Contains(n, "mtmd") }) {
				require.ErrorContains(t, inspectErr, "does not support image chat")
				assert.ErrorContains(t, installErr, "does not support image chat")
				return
			}
			require.NoError(t, inspectErr)
			assert.Positive(t, status.DownloadBytes)
			assert.ErrorContains(t, installErr, "provide Confirm")
		})
	}

	t.Run("cached OCR model without image chat", func(t *testing.T) {
		t.Setenv("KIT_EMBEDLOCAL_TEST_CACHE", t.TempDir())
		t.Setenv("LLAMA_ARG_OFFLINE", "")
		dir := t.TempDir()
		stageSelfBundle(t, dir)
		current := filepath.Join(dir, "bin", embedassets.BundleTag)
		inst := Installation{DataDir: dir, Executable: filepath.Join(current, embedassets.ExecutableName())}
		require.NoError(t, resolveModelSubprocess(t.Context(), inst, OCRModel, false, nil))
		old := filepath.Join(dir, "bin", "v0.3.1")
		require.NoError(t, os.Rename(current, old))
		for _, name := range pinnedNativeFiles(t) {
			if isMTMD(name) {
				require.NoError(t, os.Remove(filepath.Join(old, name)))
			}
		}
		status, err := Inspect(t.Context(), Options{DataDir: dir, Model: OCRModel})
		require.NoError(t, err)
		assert.False(t, status.Installed)
		_, err = Install(t.Context(), InstallOptions{
			DataDir: dir, Model: OCRModel,
			Confirm: func(context.Context, int64) (bool, error) { return false, nil },
		})
		require.ErrorContains(t, err, "download declined")
	})
}

func TestInstallTextAliasesReuseCachedBundle(t *testing.T) {
	for _, alias := range []string{"nomic-embed-text:latest", "nomic-embed-text:v1.5"} {
		for _, approval := range []string{"nil confirm", "declined"} {
			t.Run(alias+"/"+approval, func(t *testing.T) {
				client, bundle, assets, calls, closeServer := installFixture(t, "", nil)
				opts := InstallOptions{
					DataDir: t.TempDir(),
					Model:   alias,
					Confirm: func(context.Context, int64) (bool, error) { return true, nil },
				}
				current, err := install(t.Context(), opts, client, bundle, assets)
				require.NoError(t, err)
				older := filepath.Join(opts.DataDir, "bin", "v0.2.1")
				require.NoError(t, os.Rename(filepath.Dir(current.Executable), older))
				mtmd, err := filepath.Glob(filepath.Join(older, "*mtmd.*"))
				require.NoError(t, err)
				for _, path := range mtmd {
					require.NoError(t, os.Remove(path))
				}
				closeServer()

				if approval == "nil confirm" {
					opts.Confirm = nil
				} else {
					opts.Confirm = func(context.Context, int64) (bool, error) { return false, nil }
				}
				got, err := install(t.Context(), opts, client, bundle, assets)
				require.NoError(t, err)
				assert.Equal(t, filepath.Join(older, embedassets.ExecutableName()), got.Executable)
				assert.Equal(t, int64(1), requestCount(calls, "/archive"))
			})
		}
	}
}

func makeBundleArchiveBytes(t *testing.T, nativeFiles []string) (name string, data []byte, digest string) {
	t.Helper()
	var archive bytes.Buffer
	names := append(slices.Clone(nativeFiles), embedassets.ExecutableName())
	suffix := ".tar.gz"
	if runtime.GOOS == "windows" {
		suffix = ".zip"
		writer := zip.NewWriter(&archive)
		for _, n := range names {
			out, err := writer.Create(n)
			require.NoError(t, err)
			_, err = out.Write([]byte("fixture"))
			require.NoError(t, err)
		}
		require.NoError(t, writer.Close())
	} else {
		compressor := gzip.NewWriter(&archive)
		writer := tar.NewWriter(compressor)
		for _, n := range names {
			require.NoError(t, writer.WriteHeader(&tar.Header{Name: n, Size: 7, Mode: 0o755}))
			_, err := writer.Write([]byte("fixture"))
			require.NoError(t, err)
		}
		require.NoError(t, writer.Close())
		require.NoError(t, compressor.Close())
	}
	name = "kennembed_" + strings.TrimPrefix(embedassets.BundleTag, "v") + "_" + runtime.GOOS + "_" + runtime.GOARCH + suffix
	sum := sha256.Sum256(archive.Bytes())
	return name, archive.Bytes(), hex.EncodeToString(sum[:])
}

func TestInstallFromSourceDirOffline(t *testing.T) {
	blockedClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			require.Failf(t, "offline SourceDir install must not access the network", "request %s", r.URL)
			return nil, errors.New("network disabled")
		}),
	}

	nativeFiles := pinnedNativeFiles(t)
	bundleName, bundleBytes, bundleDigest := makeBundleArchiveBytes(t, nativeFiles)
	resolveBundle := func() (embedassets.Bundle, error) {
		return embedassets.Bundle{
			Asset: embedassets.Asset{
				Name:   bundleName,
				URL:    "https://example.invalid/releases/" + bundleName,
				Digest: bundleDigest,
				Size:   int64(len(bundleBytes)),
			},
			NativeFiles: slices.Clone(nativeFiles),
		}, nil
	}

	faceData := []byte("verified-face-onnx-bytes")
	faceSum := sha256.Sum256(faceData)
	faceAssets := []embedassets.Asset{
		{
			Name:   "glintr100.onnx",
			URL:    "https://example.invalid/models/glintr100.onnx",
			Digest: hex.EncodeToString(faceSum[:]),
			Size:   int64(len(faceData)),
		},
		{
			Name:   "yunet.onnx",
			URL:    "https://example.invalid/models/yunet.onnx",
			Digest: hex.EncodeToString(faceSum[:]),
			Size:   int64(len(faceData)),
		},
	}

	libName, wheelBytes, wheelDigest := makePackWheelFixture(t)
	pack := embedassets.GPUPack{
		Name:    embedassets.PackTensorRTRTX,
		Kind:    embedassets.PackKindORTPlugin,
		GOOS:    runtime.GOOS,
		GOARCH:  runtime.GOARCH,
		Library: libName,
		Archives: []embedassets.Asset{{
			Name:   "ort-rtx.whl",
			URL:    "https://example.invalid/packs/ort-rtx.whl",
			Digest: wheelDigest,
			Size:   int64(len(wheelBytes)),
		}},
	}
	planner := func(_ context.Context, b string) (packPlan, error) {
		return planPacksFromList(t.Context(), b, []embedassets.GPUPack{pack}), nil
	}

	t.Run("succeeds with network blocked for bundle, face models, and GPU pack", func(t *testing.T) {
		srcDir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(srcDir, bundleName), bundleBytes, 0o600))
		for _, a := range faceAssets {
			require.NoError(t, os.WriteFile(filepath.Join(srcDir, a.Name), faceData, 0o600))
		}
		require.NoError(t, os.WriteFile(filepath.Join(srcDir, "ort-rtx.whl"), wheelBytes, 0o600))

		dataDir := t.TempDir()
		inst, err := installWithPackPlanner(t.Context(), InstallOptions{
			DataDir:   dataDir,
			Model:     FaceModel,
			SourceDir: srcDir,
		}, blockedClient, resolveBundle, faceAssets, planner)
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dataDir, "bin", embedassets.BundleTag, embedassets.ExecutableName()), inst.Executable)
		require.NoError(t, checkBundle(filepath.Dir(inst.Executable)))
		faceDir, _, err := embedassets.SelectedModel(dataDir, FaceModel)
		require.NoError(t, err)
		assert.FileExists(t, filepath.Join(faceDir, "glintr100.onnx"))
		assert.FileExists(t, filepath.Join(faceDir, "yunet.onnx"))
		_, err = embedassets.VerifyPack(filepath.Dir(inst.Executable), pack)
		require.NoError(t, err)
	})

	t.Run("wrong digest in SourceDir is rejected", func(t *testing.T) {
		srcDir := t.TempDir()
		corrupt := bytes.Clone(bundleBytes)
		corrupt[0] ^= 0xff
		require.NoError(t, os.WriteFile(filepath.Join(srcDir, bundleName), corrupt, 0o600))
		_, err := installWithPackPlanner(t.Context(), InstallOptions{
			DataDir:   t.TempDir(),
			SourceDir: srcDir,
		}, blockedClient, resolveBundle, nil, nil)
		require.ErrorContains(t, err, "SHA-256 mismatch")
	})

	t.Run("missing files return error listing exact filenames and URLs to fetch", func(t *testing.T) {
		srcDir := t.TempDir()
		_, err := installWithPackPlanner(t.Context(), InstallOptions{
			DataDir:   t.TempDir(),
			Model:     FaceModel,
			SourceDir: srcDir,
		}, blockedClient, resolveBundle, faceAssets, nil)
		var missing *embedassets.MissingSourceAssetsError
		require.ErrorAs(t, err, &missing)
		assert.Contains(t, err.Error(), bundleName)
		assert.Contains(t, err.Error(), "https://example.invalid/releases/"+bundleName)
		assert.Contains(t, err.Error(), "glintr100.onnx")
		assert.Contains(t, err.Error(), "https://example.invalid/models/glintr100.onnx")
		assert.Contains(t, err.Error(), "yunet.onnx")
		assert.Contains(t, err.Error(), "https://example.invalid/models/yunet.onnx")
	})
}

func runResolveModelHelper(args []string) int {
	flags := pflag.NewFlagSet("kennembed", pflag.ContinueOnError)
	ref := flags.String("resolve-model", "", "")
	dataDir := flags.String("data-dir", os.Getenv("KENNEMBED_DATA_DIR"), "")
	offline := flags.Bool("offline", false, "")
	if flags.Parse(args) != nil || *ref == "" {
		return 2
	}
	if os.Getenv("KIT_EMBEDLOCAL_TEST_BAD_CONFIG") != "" {
		fmt.Fprintln(os.Stderr, "kennembed.toml: unknown key")
		return 2
	}
	if report := os.Getenv("KIT_MODEL_REPORT"); report != "" {
		if *ref == "ggml-org/GLM-OCR-GGUF:Q8_0" {
			*ref = filepath.Join(*dataDir, "glm-ocr", "GLM-OCR-Q8_0.gguf")
		}
		path, err := fixtureModel(*ref, *offline)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if os.WriteFile(report, []byte(path), 0o600) != nil {
			return 1
		}
		return 0
	}
	cacheDir := os.Getenv("KIT_EMBEDLOCAL_TEST_CACHE")
	if cacheDir == "" {
		fmt.Fprintln(os.Stderr, "KIT_EMBEDLOCAL_TEST_CACHE is required")
		return 3
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	logFile, err := os.OpenFile(filepath.Join(cacheDir, "calls.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err == nil {
		_, _ = fmt.Fprintf(logFile, "%s offline=%t\n", *ref, *offline)
		_ = logFile.Close()
	}
	sum := sha256.Sum256([]byte(*ref))
	marker := filepath.Join(cacheDir, hex.EncodeToString(sum[:])+".gguf")
	if *offline {
		if os.Getenv("KIT_EMBEDLOCAL_TEST_HANG_OFFLINE") != "" {
			<-time.After(30 * time.Second)
		}
		if _, err := os.Stat(marker); err == nil {
			fmt.Fprintln(os.Stdout, marker)
			return 0
		}
		fmt.Fprintln(os.Stderr, "model not found in cache (offline)")
		return 1
	}
	if hangFile := os.Getenv("KIT_EMBEDLOCAL_TEST_HANG"); hangFile != "" {
		_ = os.WriteFile(hangFile, []byte("started"), 0o600)
		// Keep a timer pending so the runtime cannot report a deadlock
		// before the parent cancels the subprocess.
		<-time.After(30 * time.Second)
		return 5
	}
	if err := os.WriteFile(marker, append([]byte("GGUF"), make([]byte, 16)...), 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 4
	}
	fmt.Fprintln(os.Stdout, marker)
	return 0
}

func stageSelfBundle(t *testing.T, dataDir string) {
	t.Helper()
	bundleDir := filepath.Join(dataDir, "bin", embedassets.BundleTag)
	require.NoError(t, os.MkdirAll(bundleDir, 0o700))
	for _, name := range pinnedNativeFiles(t) {
		require.NoError(t, os.WriteFile(filepath.Join(bundleDir, name), []byte("fixture"), 0o755))
	}
	exe, err := os.Executable()
	require.NoError(t, err)
	binBytes, err := os.ReadFile(exe)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(bundleDir, embedassets.ExecutableName()), binBytes, 0o755))
}

func TestInstallPrefetchesDefaultModelViaSubprocess(t *testing.T) {
	t.Run("default install fetches nomic via subprocess then reuses offline", func(t *testing.T) {
		cacheDir := t.TempDir()
		t.Setenv("KIT_EMBEDLOCAL_TEST_CACHE", cacheDir)
		t.Setenv("LLAMA_ARG_OFFLINE", "")
		dataDir := t.TempDir()
		stageSelfBundle(t, dataDir)

		var confirmed int64
		inst, err := Install(t.Context(), InstallOptions{
			DataDir: dataDir,
			Confirm: func(_ context.Context, size int64) (bool, error) {
				confirmed = size
				return true, nil
			},
		})
		require.NoError(t, err)
		assert.Equal(t, filepath.Join(dataDir, "bin", embedassets.BundleTag, embedassets.ExecutableName()), inst.Executable)
		assert.Equal(t, int64(defaultModelDownloadBytes), confirmed)

		calls, err := os.ReadFile(filepath.Join(cacheDir, "calls.log"))
		require.NoError(t, err)
		assert.Equal(t,
			embedassets.DefaultTextHFRef+" offline=true\n"+embedassets.DefaultTextHFRef+" offline=false\n",
			string(calls),
		)

		// Second Install finds the model offline without asking Confirm or downloading.
		again, err := Install(t.Context(), InstallOptions{
			DataDir: dataDir,
			Confirm: func(context.Context, int64) (bool, error) {
				require.FailNow(t, "already-cached default model must reuse offline without Confirm")
				return false, nil
			},
		})
		require.NoError(t, err)
		assert.Equal(t, inst.Executable, again.Executable)
		assert.Equal(t, inst.DataDir, again.DataDir)
		// The subprocess fixture exits with an error for each GPU probe.
		assert.Equal(t, GPUPackFailed, again.GPUPack.Status)
		require.ErrorContains(t, again.GPUPack.Err, "probe GPU")
	})

	for _, tc := range []struct {
		ref      string
		wantSize int64
	}{
		{embedassets.DefaultTextHFRef, defaultModelDownloadBytes},
		{Granite30MModel, granite30MDownloadBytes},
		{EmbeddingGemma300MModel, embeddingGemma300MDownloadBytes},
		{Nemotron35Embed1BModel, nemotron35Embed1BDownloadBytes},
		{Nemotron35Embed8BModel, nemotron35Embed8BDownloadBytes},
		{OCRModel, 1_434_837_056},
		{TinyOCRModel, 6_243_229},
	} {
		t.Run(tc.ref, func(t *testing.T) {
			cacheDir := t.TempDir()
			t.Setenv("KIT_EMBEDLOCAL_TEST_CACHE", cacheDir)
			t.Setenv("LLAMA_ARG_OFFLINE", "")
			dataDir := t.TempDir()
			stageSelfBundle(t, dataDir)

			var confirmed int64
			inst, err := Install(t.Context(), InstallOptions{
				DataDir: dataDir,
				Model:   tc.ref,
				Confirm: func(_ context.Context, size int64) (bool, error) {
					confirmed = size
					return true, nil
				},
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantSize, confirmed)
			if tc.ref == TinyOCRModel {
				assert.Empty(t, inst.GPUPack)
			}
			calls, err := os.ReadFile(filepath.Join(cacheDir, "calls.log"))
			require.NoError(t, err)
			assert.Equal(t,
				tc.ref+" offline=true\n"+tc.ref+" offline=false\n",
				string(calls),
			)
			_, err = Install(t.Context(), InstallOptions{
				DataDir: dataDir,
				Model:   tc.ref,
				Confirm: func(context.Context, int64) (bool, error) {
					require.FailNow(t, "cached model must not require confirmation")
					return false, nil
				},
			})
			require.NoError(t, err)
			calls, err = os.ReadFile(filepath.Join(cacheDir, "calls.log"))
			require.NoError(t, err)
			assert.Equal(t, tc.ref+" offline=true\n"+tc.ref+" offline=false\n"+tc.ref+" offline=true\n", string(calls))
		})
	}

	t.Run("another HF model downloads on first use, not at install", func(t *testing.T) {
		cacheDir := t.TempDir()
		t.Setenv("KIT_EMBEDLOCAL_TEST_CACHE", cacheDir)
		t.Setenv("LLAMA_ARG_OFFLINE", "")
		dataDir := t.TempDir()
		stageSelfBundle(t, dataDir)

		const customRef = "Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0"
		_, err := Install(t.Context(), InstallOptions{
			DataDir: dataDir,
			Model:   customRef,
			Confirm: func(_ context.Context, size int64) (bool, error) {
				assert.NotEqual(t, int64(defaultModelDownloadBytes), size, "Confirm must not quote nomic's size for another model")
				return true, nil
			},
		})
		require.NoError(t, err)
		assert.NoFileExists(t, filepath.Join(cacheDir, "calls.log"), "a model of unknown size must not download at install")
	})

	t.Run("uncached default model requires confirmation before download", func(t *testing.T) {
		for _, mode := range []string{"nil confirm", "declined"} {
			t.Run(mode, func(t *testing.T) {
				cacheDir := t.TempDir()
				t.Setenv("KIT_EMBEDLOCAL_TEST_CACHE", cacheDir)
				t.Setenv("LLAMA_ARG_OFFLINE", "")
				dataDir := t.TempDir()
				stageSelfBundle(t, dataDir)

				opts := InstallOptions{DataDir: dataDir}
				if mode == "declined" {
					opts.Confirm = func(_ context.Context, size int64) (bool, error) {
						assert.Equal(t, int64(defaultModelDownloadBytes), size)
						return false, nil
					}
				}
				_, err := Install(t.Context(), opts)
				require.Error(t, err)
				calls, err := os.ReadFile(filepath.Join(cacheDir, "calls.log"))
				require.NoError(t, err)
				assert.Equal(t, embedassets.DefaultTextHFRef+" offline=true\n", string(calls), "online download must not run without approval")
			})
		}
	})

	t.Run("caller cancellation stops resolve-model subprocess", func(t *testing.T) {
		cacheDir := t.TempDir()
		hangMarker := filepath.Join(t.TempDir(), "started")
		t.Setenv("KIT_EMBEDLOCAL_TEST_CACHE", cacheDir)
		t.Setenv("KIT_EMBEDLOCAL_TEST_HANG", hangMarker)
		t.Setenv("LLAMA_ARG_OFFLINE", "")
		dataDir := t.TempDir()
		stageSelfBundle(t, dataDir)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			_, err := Install(ctx, InstallOptions{
				DataDir: dataDir,
				Confirm: func(context.Context, int64) (bool, error) { return true, nil },
			})
			done <- err
		}()
		require.Eventually(t, func() bool {
			_, err := os.Stat(hangMarker)
			return err == nil
		}, 5*time.Second, 10*time.Millisecond)
		cancel()
		require.ErrorIs(t, <-done, context.Canceled)
	})

	t.Run("exported Install confirms bundle plus default model bytes on fresh text install", func(t *testing.T) {
		t.Setenv("LLAMA_ARG_OFFLINE", "")
		var asked int64
		_, err := Install(t.Context(), InstallOptions{
			DataDir: t.TempDir(),
			Confirm: func(_ context.Context, size int64) (bool, error) {
				asked = size
				return false, nil
			},
		})
		require.ErrorContains(t, err, "declined")
		assert.Equal(t, bundleSize(t, embedassets.CurrentBundle)+defaultModelDownloadBytes, asked)

		// A local Model skips HF prefetch, so Confirm asks only for the bundle.
		localGGUF := filepath.Join(t.TempDir(), "local.gguf")
		require.NoError(t, os.WriteFile(localGGUF, append([]byte("GGUF"), make([]byte, 16)...), 0o600))
		_, err = Install(t.Context(), InstallOptions{
			DataDir: t.TempDir(),
			Model:   localGGUF,
			Confirm: func(_ context.Context, size int64) (bool, error) {
				asked = size
				return false, nil
			},
		})
		require.ErrorContains(t, err, "declined")
		assert.Equal(t, bundleSize(t, embedassets.CurrentBundle), asked)
	})
}

func TestInstallPrefetchSkipsAndFreshInstallOrder(t *testing.T) {
	t.Run("fresh install prefetches after bundle and survives declined GPU pack", func(t *testing.T) {
		t.Setenv("LLAMA_ARG_OFFLINE", "")
		client, bundle, _, _, _ := installFixture(t, "", nil)
		pack := embedassets.GPUPack{
			Name:    embedassets.PackLlamaCUDA,
			Kind:    embedassets.PackKindLlamaBackend,
			GOOS:    runtime.GOOS,
			GOARCH:  runtime.GOARCH,
			Library: "libggml-cuda.so",
			Archives: []embedassets.Asset{{
				Name:   "cuda.tar.gz",
				URL:    "https://example.invalid/cuda.tar.gz",
				Digest: strings.Repeat("a", 64),
				Size:   12345,
			}},
		}
		planner := func(_ context.Context, b string) (packPlan, error) {
			return planPacksFromList(t.Context(), b, []embedassets.GPUPack{pack}), nil
		}
		var confirms []int64
		var prefetches []string
		prefetch := func(_ context.Context, inst Installation, ref string, offline bool, _ []string) error {
			assert.FileExists(t, inst.Executable)
			prefetches = append(prefetches, fmt.Sprintf("%s offline=%t", ref, offline))
			if offline {
				return errors.New("cache miss")
			}
			return nil
		}
		_, err := installWithHooks(t.Context(), InstallOptions{
			DataDir: t.TempDir(),
			Confirm: func(_ context.Context, size int64) (bool, error) {
				confirms = append(confirms, size)
				// Approve initial bundle+model install, decline optional GPU pack.
				return len(confirms) == 1, nil
			},
		}, client, bundle, nil, planner, prefetch)
		require.NoError(t, err)
		assert.Equal(t, []int64{bundleSize(t, bundle) + defaultModelDownloadBytes, 12345}, confirms)
		assert.Equal(t, []string{
			embedassets.DefaultTextHFRef + " offline=true",
			embedassets.DefaultTextHFRef + " offline=false",
		}, prefetches)
	})

	t.Run("skips prefetch for local path, ollama, face, offline env, and SourceDir", func(t *testing.T) {
		localGGUF := filepath.Join(t.TempDir(), "custom.gguf")
		require.NoError(t, os.WriteFile(localGGUF, append([]byte("GGUF"), make([]byte, 16)...), 0o600))

		for _, tc := range []struct {
			name       string
			opts       InstallOptions
			offlineEnv string
			sourceDir  bool
		}{
			{name: "local Model", opts: InstallOptions{Model: localGGUF}},
			{name: "ollama Model", opts: InstallOptions{Model: "ollama:demo"}},
			{name: "FaceModel", opts: InstallOptions{Model: FaceModel}},
			{name: "LLAMA_ARG_OFFLINE", opts: InstallOptions{}, offlineEnv: "1"},
			{name: "SourceDir", opts: InstallOptions{}, sourceDir: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("LLAMA_ARG_OFFLINE", tc.offlineEnv)
				client, bundle, _, _, _ := installFixture(t, "", nil)
				opts := tc.opts
				opts.DataDir = t.TempDir()
				opts.Confirm = func(_ context.Context, size int64) (bool, error) {
					assert.Equal(t, bundleSize(t, bundle), size)
					return true, nil
				}
				if tc.sourceDir {
					nativeFiles := pinnedNativeFiles(t)
					bundleName, bundleBytes, bundleDigest := makeBundleArchiveBytes(t, nativeFiles)
					srcDir := t.TempDir()
					require.NoError(t, os.WriteFile(filepath.Join(srcDir, bundleName), bundleBytes, 0o600))
					opts.SourceDir = srcDir
					opts.Confirm = nil
					bundle = func() (embedassets.Bundle, error) {
						return embedassets.Bundle{
							Asset: embedassets.Asset{
								Name:   bundleName,
								URL:    "https://example.invalid/" + bundleName,
								Digest: bundleDigest,
								Size:   int64(len(bundleBytes)),
							},
							NativeFiles: slices.Clone(nativeFiles),
						}, nil
					}
				}
				prefetchCalled := false
				_, err := installWithHooks(t.Context(), opts, client, bundle, nil, nil, func(context.Context, Installation, string, bool, []string) error {
					prefetchCalled = true
					return errors.New("prefetch must not be called")
				})
				require.NoError(t, err)
				assert.False(t, prefetchCalled)
			})
		}
	})
}

func TestNemotronOfflineInstalls(t *testing.T) {
	for _, mode := range []string{"environment", "source directory"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("KIT_EMBEDLOCAL_TEST_CACHE", t.TempDir())
			t.Setenv("LLAMA_ARG_OFFLINE", "")
			dir := t.TempDir()
			stageSelfBundle(t, dir)
			opts := InstallOptions{DataDir: dir, Model: Nemotron35Embed8BModel}
			if mode == "environment" {
				t.Setenv("LLAMA_ARG_OFFLINE", "1")
			} else {
				opts.SourceDir = t.TempDir()
			}
			_, err := Install(t.Context(), opts)
			require.NoError(t, err)
			assert.NoFileExists(t, filepath.Join(os.Getenv("KIT_EMBEDLOCAL_TEST_CACHE"), "calls.log"))
		})
	}
}
