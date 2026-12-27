package embedlocal

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/kit/embedlocal/embedassets"
)

func TestInspectModelDataDir(t *testing.T) {
	isolateHub(t)
	t.Setenv("KENNEMBED_DATA_DIR", t.TempDir())
	dir := t.TempDir()
	stageSelfBundle(t, dir)
	hubFile(t, dir, "glm-ocr/GLM-OCR-Q8_0.gguf", "GGUF")
	hubFile(t, dir, "models/local.gguf", "GGUF")
	for _, model := range []string{"ggml-org/GLM-OCR-GGUF:Q8_0", "./models/local.gguf"} {
		t.Run(model, func(t *testing.T) {
			got, err := Inspect(t.Context(), Options{DataDir: dir, Model: model})
			require.NoError(t, err)
			assert.True(t, got.Installed)
		})
	}
}

func TestInspectOfflineMissingModels(t *testing.T) {
	isolateHub(t)
	t.Setenv("LLAMA_ARG_OFFLINE", "1")
	dir := t.TempDir()
	stageSelfBundle(t, dir)
	// Only the caller's working directory contains a file named like the repository.
	t.Chdir(t.TempDir())
	hubFile(t, ".", "org/model", "GGUF")
	refs := []string{"org/model"}
	for _, model := range textModels {
		refs = append(refs, model.Name)
	}
	for _, ref := range refs {
		got, err := Inspect(t.Context(), Options{DataDir: dir, Model: ref, SkipOllama: true})
		require.NoError(t, err)
		assert.True(t, got.ModelBlocked, ref)
	}
}

func TestInspectModelOnInstalledServer(t *testing.T) {
	t.Setenv("KIT_EMBEDLOCAL_TEST_CACHE", t.TempDir())
	t.Setenv("LLAMA_ARG_OFFLINE", "")
	dir := t.TempDir()
	stageSelfBundle(t, dir)
	opts := Options{DataDir: dir, Model: Granite30MModel, SkipOllama: true}

	got, err := Inspect(t.Context(), opts)
	require.NoError(t, err)
	assert.False(t, got.Installed)
	assert.False(t, got.ModelBlocked)
	assert.Equal(t, int64(granite30MDownloadBytes), got.DownloadBytes)

	current, err := Install(t.Context(), InstallOptions{
		DataDir: dir,
		Model:   Granite30MModel,
		Confirm: func(context.Context, int64) (bool, error) { return true, nil },
	})
	require.NoError(t, err)
	got, err = Inspect(t.Context(), opts)
	require.NoError(t, err)
	assert.True(t, got.Installed)
	assert.Zero(t, got.DownloadBytes)

	for _, tc := range []struct {
		model, offline     string
		installed, blocked bool
	}{
		{Granite30MModel, "1", true, false},
		{EmbeddingGemma300MModel, "1", false, true},
		{"./models/missing.gguf", "1", false, false},
		{"models/missing.gguf", "1", false, false},
		{"ollama:demo", "1", false, false},
		{"someone/embed-GGUF:Q8_0", "", false, false},
	} {
		t.Run(tc.model, func(t *testing.T) {
			t.Setenv("LLAMA_ARG_OFFLINE", tc.offline)
			got, err := Inspect(t.Context(), Options{DataDir: dir, Model: tc.model})
			require.NoError(t, err)
			assert.Equal(t, tc.installed, got.Installed)
			assert.Equal(t, tc.blocked, got.ModelBlocked)
			assert.Zero(t, got.DownloadBytes)
		})
	}

	t.Setenv("KIT_EMBEDLOCAL_TEST_BAD_CONFIG", "1")
	_, err = Inspect(t.Context(), opts)
	require.ErrorContains(t, err, "kennembed.toml: unknown key")
	_, err = Install(t.Context(), InstallOptions{DataDir: dir, Model: Granite30MModel, Confirm: func(context.Context, int64) (bool, error) {
		require.FailNow(t, "a config error must not ask for a download")
		return false, nil
	}})
	require.ErrorContains(t, err, "kennembed.toml: unknown key")
	t.Setenv("KIT_EMBEDLOCAL_TEST_BAD_CONFIG", "")

	// The cached model is reported found only after the hang, so the 0 above
	// becomes the model size only if the check is cut off.
	t.Setenv("KIT_EMBEDLOCAL_TEST_HANG_OFFLINE", "1")
	for _, tc := range []struct {
		offline string
		bytes   int64
	}{
		{"", granite30MDownloadBytes},
		{"1", 0},
	} {
		t.Run("timeout offline="+tc.offline, func(t *testing.T) {
			t.Setenv("LLAMA_ARG_OFFLINE", tc.offline)
			//nolint:kennlint // deadlinetest: expiry is asserted against a real hung subprocess
			got, err := inspect(t.Context(), opts, "", 100*time.Millisecond)
			require.NoError(t, err)
			assert.Equal(t, Status{DownloadBytes: tc.bytes}, got)
		})
	}
	t.Setenv("KIT_EMBEDLOCAL_TEST_HANG_OFFLINE", "")

	t.Run("missing server", func(t *testing.T) {
		t.Setenv("LLAMA_ARG_OFFLINE", "1")
		got, err := Inspect(t.Context(), Options{DataDir: t.TempDir(), Model: EmbeddingGemma300MModel})
		require.NoError(t, err)
		assert.Equal(t, Status{DownloadBytes: bundleSize(t, embedassets.CurrentBundle)}, got)
	})

	t.Run("older server", func(t *testing.T) {
		older := filepath.Join(dir, "bin", "v0.0.2")
		require.NoError(t, os.Rename(filepath.Dir(current.Executable), older))
		got, err := Inspect(t.Context(), opts)
		require.NoError(t, err)
		assert.True(t, got.Installed)
		assert.False(t, got.ModelBlocked)
		assert.Equal(t, bundleSize(t, embedassets.CurrentBundle), got.DownloadBytes)

		t.Setenv("LLAMA_ARG_OFFLINE", "1")
		got, err = Inspect(t.Context(), Options{DataDir: dir, Model: EmbeddingGemma300MModel})
		require.NoError(t, err)
		assert.Equal(t, Status{ModelBlocked: true, DownloadBytes: bundleSize(t, embedassets.CurrentBundle)}, got)
	})
}

func TestInspectFiles(t *testing.T) {
	t.Setenv("LLAMA_ARG_OFFLINE", "")
	bundleDownloadBytes := bundleSize(t, embedassets.CurrentBundle)
	_, faces, err := embedassets.SelectedModel("", FaceModel)
	require.NoError(t, err)
	var totalFaceBytes int64
	for _, asset := range faces {
		totalFaceBytes += asset.Size
	}
	for _, tc := range []struct {
		name, selected, installed string
		bundle, model             bool
		wantInstalled             bool
		cached, otherCached       string
		bytes                     int64
	}{
		{name: "missing directory", bytes: bundleDownloadBytes},
		{name: "complete text bundle", bundle: true},
		{name: "faces missing from text installation", selected: FaceModel, bundle: true, bytes: totalFaceBytes},
		{name: "text complete with face installation", selected: TextModel, installed: FaceModel, bundle: true, model: true},
		{name: "faces complete", selected: FaceModel, installed: FaceModel, bundle: true, model: true, wantInstalled: true},
		{name: "cached text default", cached: "v0.0.2", bytes: bundleDownloadBytes},
		{name: "cached text explicit", selected: TextModel, cached: "v0.0.2", bytes: bundleDownloadBytes},
		{name: "cached text latest alias", selected: "nomic-embed-text:latest", cached: "v0.0.2", bytes: bundleDownloadBytes},
		{name: "newer cached text", cached: "v9.0.0"},
		{name: "newer cached text latest alias", selected: "nomic-embed-text:latest", cached: "v9.0.0"},
		{name: "newer cached text v1.5 alias", selected: "nomic-embed-text:v1.5", cached: "v9.0.0"},
		{name: "older and newer cached text", cached: "v0.0.2", otherCached: "v9.0.0", bytes: bundleDownloadBytes},
		{name: "faces require current bundle", selected: FaceModel, installed: FaceModel, cached: "v0.0.2", model: true, bytes: bundleDownloadBytes},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "shared")
			var versions []string
			if tc.bundle {
				versions = append(versions, embedassets.BundleTag)
			}
			if tc.cached != "" {
				versions = append(versions, tc.cached)
			}
			if tc.otherCached != "" {
				versions = append(versions, tc.otherCached)
			}
			for _, version := range versions {
				bundle := filepath.Join(dir, "bin", version)
				require.NoError(t, os.MkdirAll(bundle, 0o700))
				files := embedassets.NativeFiles()
				if version == embedassets.BundleTag {
					files = pinnedNativeFiles(t)
				}
				for _, name := range append(files, embedassets.ExecutableName()) {
					require.NoError(t, os.WriteFile(filepath.Join(bundle, name), []byte("fixture"), 0o700))
				}
			}
			if tc.model && tc.installed != "" {
				model, assets, err := embedassets.SelectedModel(dir, tc.installed)
				require.NoError(t, err)
				require.NoError(t, os.MkdirAll(model, 0o700))
				for _, a := range assets {
					f, err := os.Create(filepath.Join(model, a.Name))
					require.NoError(t, err)
					require.NoError(t, f.Truncate(a.Size))
					require.NoError(t, f.Close())
				}
			}
			got, err := Inspect(t.Context(), Options{DataDir: dir, Model: tc.selected, SkipOllama: true})
			require.NoError(t, err)
			want := tc.bytes
			if tc.selected != FaceModel {
				// A missing or placeholder server cannot report a cached model.
				want += defaultModelDownloadBytes
			}
			assert.Equal(t, Status{Installed: tc.wantInstalled, DownloadBytes: want}, got)
			if tc.name == "missing directory" {
				assert.NoDirExists(t, dir)
			}
		})
	}
}

func TestInspectOllama(t *testing.T) {
	for _, tc := range []struct {
		name, model     string
		status          int
		skip, available bool
	}{
		{name: "supported", status: http.StatusOK, available: true},
		{name: "skipped", status: http.StatusOK, skip: true},
		{name: "unavailable", status: http.StatusServiceUnavailable},
		{name: "faces skip text provider", model: FaceModel, status: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probes atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { probes.Add(1); w.WriteHeader(tc.status) }))
			defer server.Close()
			got, err := inspect(t.Context(), Options{DataDir: t.TempDir(), Model: tc.model, SkipOllama: tc.skip}, server.URL, 10*time.Second)
			require.NoError(t, err)
			assert.Equal(t, tc.available, got.OllamaAvailable)
			want := int32(1)
			if tc.skip || tc.model == FaceModel {
				want = 0
			}
			assert.Equal(t, want, probes.Load())
		})
	}
}

func TestInspectCancellationAndErrors(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := Inspect(ctx, Options{DataDir: t.TempDir(), SkipOllama: true})
	require.ErrorIs(t, err, context.Canceled)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { cancel(); <-release }))
	defer func() { close(release); server.Close() }()
	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	_, err = inspect(ctx, Options{DataDir: t.TempDir()}, server.URL, 10*time.Second)
	require.ErrorIs(t, err, context.Canceled)
	_, err = Inspect(t.Context(), Options{DataDir: t.TempDir() + "\x00", SkipOllama: true})
	require.Error(t, err)
}

func TestInspectInstallInAnotherProcess(t *testing.T) {
	t.Setenv("LLAMA_ARG_OFFLINE", "")
	dir := t.TempDir()
	exe, err := os.Executable()
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestInspectLockProcess$", "--", dir)
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	waited := false
	defer func() {
		_ = stdin.Close()
		if !waited {
			_ = cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "locked\n", line)
	got, err := Inspect(t.Context(), Options{DataDir: dir, SkipOllama: true})
	require.NoError(t, err)
	assert.Equal(t, Status{Installing: true, DownloadBytes: bundleSize(t, embedassets.CurrentBundle) + defaultModelDownloadBytes}, got)
	// Returning before stdin closes proves Inspect did not wait on the child's lock.
	require.NoError(t, stdin.Close())
	require.NoError(t, cmd.Wait())
	waited = true
	got, err = Inspect(t.Context(), Options{DataDir: dir, SkipOllama: true})
	require.NoError(t, err)
	assert.False(t, got.Installing, "leftover staging is idle after the installer exits")
}

func TestInspectLockProcess(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--" {
		return
	}
	release, err := (daemon.RuntimeStore{Dir: os.Args[len(os.Args)-1], Prefix: installLockPrefix}).AcquireStartLock(t.Context())
	require.NoError(t, err)
	defer release()
	require.NoError(t, os.Mkdir(filepath.Join(os.Args[len(os.Args)-1], installStagePrefix+"active"), 0o700))
	_, err = os.Stdout.WriteString("locked\n")
	require.NoError(t, err)
	var b [1]byte
	_, _ = os.Stdin.Read(b[:])
}

func TestInspectInstallApproval(t *testing.T) {
	client, bundle, assets, _, _ := installFixture(t, "", nil)
	dir := t.TempDir()
	var confirmed, progressed bool
	_, err := install(t.Context(), InstallOptions{
		DataDir: dir,
		Confirm: func(ctx context.Context, _ int64) (bool, error) {
			got, err := Inspect(ctx, Options{DataDir: dir, SkipOllama: true})
			require.NoError(t, err)
			assert.False(t, got.Installing, "confirmation precedes approved installation")
			confirmed = true
			return true, nil
		},
		Progress: func(downloaded, _ int64) {
			if downloaded != 0 {
				return
			}
			got, err := Inspect(t.Context(), Options{DataDir: dir, SkipOllama: true})
			require.NoError(t, err)
			assert.True(t, got.Installing, "approved work owns the lock and staging directory")
			progressed = true
		},
	}, client, bundle, assets)
	require.NoError(t, err)
	assert.True(t, confirmed)
	assert.True(t, progressed)
}

func TestInspectMissingOfferedModels(t *testing.T) {
	t.Setenv("KIT_EMBEDLOCAL_TEST_CACHE", t.TempDir())
	t.Setenv("LLAMA_ARG_OFFLINE", "")
	for _, tc := range []struct {
		model string
		bytes int64
	}{
		{EmbeddingGemma300MModel, embeddingGemma300MDownloadBytes},
		{Nemotron35Embed1BModel, nemotron35Embed1BDownloadBytes},
	} {
		t.Run(tc.model, func(t *testing.T) {
			dir := t.TempDir()
			stageSelfBundle(t, dir)
			got, err := Inspect(t.Context(), Options{DataDir: dir, Model: tc.model, SkipOllama: true})
			require.NoError(t, err)
			assert.Equal(t, tc.bytes, got.DownloadBytes)
		})
	}
}

func TestInspectNemotronModel(t *testing.T) {
	t.Setenv("KIT_EMBEDLOCAL_TEST_CACHE", t.TempDir())
	t.Setenv("LLAMA_ARG_OFFLINE", "")
	dir := t.TempDir()
	stageSelfBundle(t, dir)
	opts := Options{DataDir: dir, Model: Nemotron35Embed8BModel, SkipOllama: true}
	got, err := Inspect(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, int64(nemotron35Embed8BDownloadBytes), got.DownloadBytes)
	_, err = Install(t.Context(), InstallOptions{DataDir: dir, Model: Nemotron35Embed8BModel, Confirm: func(context.Context, int64) (bool, error) { return true, nil }})
	require.NoError(t, err)
	got, err = Inspect(t.Context(), opts)
	require.NoError(t, err)
	assert.Zero(t, got.DownloadBytes)
}
