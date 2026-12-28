package embedlocal

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/kit/hometest"
)

const graniteRepo = "models--bartowski--granite-embedding-30m-english-GGUF"

func isolateHub(t *testing.T) string {
	t.Helper()
	home := hometest.Isolate(t)
	for _, k := range []string{"LLAMA_CACHE", "HF_HUB_CACHE", "HUGGINGFACE_HUB_CACHE", "HF_HOME", "LLAMA_ARG_OFFLINE"} {
		t.Setenv(k, "")
	}
	t.Setenv("KIT_MODEL_REPORT", filepath.Join(home, "used"))
	return filepath.Join(home, ".cache", "huggingface", "hub")
}

func hubFile(t *testing.T, root, name, contents string) string {
	t.Helper()
	path := filepath.Join(root, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	require.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
	return path
}

func hubModel(t *testing.T, hub, repo, contents string) {
	t.Helper()
	root := filepath.Join(hub, repo)
	hubFile(t, root, "refs/main", "abc")
	hubFile(t, root, "snapshots/abc/model.gguf", contents)
}

// Both fake server modes look up the requested snapshot when asked.
func fixtureModel(ref string, offline bool) (string, error) {
	if path, local, err := embedassets.LocalModelPath(ref); local {
		if err != nil {
			return "", err
		}
		_, err = os.Stat(path)
		return path, err
	}
	hub := os.Getenv("LLAMA_CACHE")
	if hub == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		hub = filepath.Join(home, ".cache", "huggingface", "hub")
	}
	repo, _, _ := strings.Cut(ref, ":")
	root := filepath.Join(hub, "models--"+strings.ReplaceAll(repo, "/", "--"))
	if !offline {
		if err := os.MkdirAll(filepath.Join(root, "refs"), 0o700); err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Join(root, "snapshots", "abc"), 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(root, "snapshots", "abc", "model.gguf"), []byte("bert.pooling_type"), 0o600); err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(root, "refs", "main"), []byte("abc"), 0o600); err != nil {
			return "", err
		}
	}
	commit, err := os.ReadFile(filepath.Join(root, "refs", "main"))
	if err != nil {
		return "", err
	}
	path := filepath.Join(root, "snapshots", string(commit), "model.gguf")
	_, err = os.Stat(path)
	return path, err
}

func TestModelCacheSkipsUnchangedChatModel(t *testing.T) {
	old, dir := isolateHub(t), t.TempDir()
	const repo = "models--other--chat"
	const pooled = "bert.pooling_type"
	hubModel(t, old, repo, strings.Repeat("x", len(pooled)))
	src := filepath.Join(old, repo, "snapshots", "abc", "model.gguf")
	dst := filepath.Join(dir, "hf", repo, "snapshots", "abc", "model.gguf")
	info, err := os.Stat(src)
	require.NoError(t, err)
	require.NoError(t, keepModels(t.Context(), dir))

	// Make a reread observable without changing the file's size or timestamp.
	require.NoError(t, os.WriteFile(src, []byte(pooled), 0o600))
	require.NoError(t, os.Chtimes(src, info.ModTime(), info.ModTime()))
	require.NoError(t, keepModels(t.Context(), dir))
	require.NoFileExists(t, dst)

	later := info.ModTime().Add(time.Minute)
	require.NoError(t, os.Chtimes(src, later, later))
	require.NoError(t, keepModels(t.Context(), dir))
	assert.FileExists(t, dst)
}

type cancelAfterModelMark struct {
	context.Context
	cancel context.CancelFunc
	marks  string
	checks int
}

func (c *cancelAfterModelMark) Err() error {
	if _, err := os.Stat(c.marks); err == nil {
		c.cancel()
		c.checks++
	}
	return c.Context.Err()
}

func TestModelCacheStopsBetweenShards(t *testing.T) {
	checks := func(shards int) int {
		t.Helper()
		root := t.TempDir()
		for i := range shards {
			hubFile(t, root, strings.Repeat("a", i+1)+".gguf", "weights")
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		marks := filepath.Join(t.TempDir(), "not-search")
		scan := &cancelAfterModelMark{Context: ctx, cancel: cancel, marks: marks}
		_, err := modelFiles(scan, root, t.TempDir(), marks, false, false)
		require.ErrorIs(t, err, context.Canceled)
		return scan.checks
	}
	// Each extra shard opened after cancellation would check the context before reading.
	assert.Equal(t, checks(2), checks(8))
}

func TestModelCacheRetriesCanceledScan(t *testing.T) {
	target := hubFile(t, t.TempDir(), "model.gguf", "bert.pooling_type")
	marks := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.False(t, isSearchModel(ctx, target, marks))
	assert.True(t, isSearchModel(t.Context(), target, marks))
}

func TestModelCacheChecksFirstShardFirst(t *testing.T) {
	old, dir := isolateHub(t), t.TempDir()
	hubModel(t, old, graniteRepo, "bert.pooling_type")
	snapshot := filepath.Join(graniteRepo, "snapshots", "abc")
	shards := []string{"weights-02.gguf", "weights-03.gguf", "weights-04.gguf"}
	for _, name := range shards {
		hubFile(t, old, filepath.Join(snapshot, name), "weights")
	}
	require.NoError(t, keepModels(t.Context(), dir))
	assert.NoDirExists(t, filepath.Join(dir, "not-search"))
	for _, name := range shards {
		assert.FileExists(t, filepath.Join(dir, "hf", snapshot, name))
	}
}

func TestModelCacheRetainedSnapshot(t *testing.T) {
	old, dir := isolateHub(t), t.TempDir()
	const pooled = "bert.pooling_type"
	hubModel(t, old, graniteRepo, pooled)
	require.NoError(t, keepModels(t.Context(), dir))

	snapshot := filepath.Join(graniteRepo, "snapshots", "abc")
	hubFile(t, old, filepath.Join(snapshot, "model.gguf"), strings.Repeat("x", len(pooled)))
	// Staging a replacement ref changes the directory timestamp even if main survives.
	refs := filepath.Join(dir, "hf", graniteRepo, "refs")
	before := time.Unix(1700000000, 0)
	require.NoError(t, os.Chtimes(refs, before, before))
	require.NoError(t, keepModels(t.Context(), dir))
	assert.NoDirExists(t, filepath.Join(dir, "not-search"))
	info, err := os.Stat(refs)
	require.NoError(t, err)
	assert.Equal(t, before, info.ModTime())

	hubFile(t, old, filepath.Join(snapshot, "model.gguf"), pooled)
	hubFile(t, old, filepath.Join(snapshot, "shard.gguf"), "weights")
	require.NoError(t, keepModels(t.Context(), dir))
	require.FileExists(t, filepath.Join(dir, "hf", snapshot, "shard.gguf"))

	ref := filepath.Join(refs, "main")
	require.NoError(t, os.Remove(ref))
	require.NoError(t, keepModels(t.Context(), dir))
	assert.FileExists(t, ref)
}

func TestModelCachePartialChatSnapshot(t *testing.T) {
	old, dir := isolateHub(t), t.TempDir()
	const repo = "models--other--chat"
	snapshot := filepath.Join(repo, "snapshots", "abc")
	dst := filepath.Join(dir, "hf")
	hubModel(t, old, repo, "chat")
	hubFile(t, old, filepath.Join(snapshot, "shard.gguf"), "weights")
	hubFile(t, dst, filepath.Join(snapshot, "model.gguf"), "chat")
	ref := hubFile(t, dst, filepath.Join(repo, "refs", "main"), "abc")
	require.NoError(t, keepModels(t.Context(), dir))
	require.NoFileExists(t, filepath.Join(dst, snapshot, "shard.gguf"))

	require.NoError(t, os.Remove(ref))
	hubFile(t, dst, filepath.Join(snapshot, "shard.gguf"), "weights")
	require.NoError(t, keepModels(t.Context(), dir))
	assert.NoFileExists(t, ref)
}

func TestModelCacheInstall(t *testing.T) {
	for _, tc := range []struct {
		name                                 string
		cached, conflict, blocked, unrelated bool
	}{
		{name: "cache cleanup", cached: true},
		{name: "different revision", cached: true, conflict: true},
		{name: "cannot carry", cached: true, blocked: true},
		{name: "shared"},
		{name: "copy fails", blocked: true},
		{name: "unrelated repository fails", unrelated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := isolateHub(t)
			dir := t.TempDir()
			stageSelfBundle(t, dir)
			dst := filepath.Join(dir, "hf", graniteRepo)
			if tc.cached {
				hubModel(t, old, graniteRepo, "bert.pooling_type")
			}
			if tc.unrelated {
				hubFile(t, old, "models--other--model/refs", "not a directory")
			}
			if tc.conflict {
				hubFile(t, dst, "refs/main", "previous")
			}
			if tc.blocked {
				hubFile(t, dst, "snapshots", "blocked")
			}
			opts := Options{DataDir: dir, Model: Granite30MModel}
			if tc.cached {
				status, err := Inspect(t.Context(), opts)
				require.NoError(t, err)
				if tc.conflict {
					assert.Equal(t, int64(granite30MDownloadBytes), status.DownloadBytes)
				} else {
					assert.Zero(t, status.DownloadBytes)
				}
				if !tc.conflict && !tc.blocked {
					assert.NoDirExists(t, dst)
				}
			}

			installOpts := InstallOptions{DataDir: dir, Model: Granite30MModel}
			if tc.conflict {
				var confirmed int64
				installOpts.Confirm = func(_ context.Context, n int64) (bool, error) {
					confirmed = n
					return false, nil
				}
				_, err := Install(t.Context(), installOpts)
				require.Error(t, err)
				assert.Equal(t, int64(granite30MDownloadBytes), confirmed)
				data, err := os.ReadFile(filepath.Join(dst, "refs/main"))
				require.NoError(t, err)
				assert.Equal(t, "previous", string(data))
			}
			if !tc.cached || tc.conflict {
				installOpts.Confirm = func(context.Context, int64) (bool, error) { return true, nil }
			}
			inst, err := Install(t.Context(), installOpts)
			// A server started before the update still uses the default cache.
			assert.FileExists(t, filepath.Join(old, graniteRepo, "snapshots/abc/model.gguf"))
			if tc.blocked {
				require.ErrorContains(t, err, "snapshots")
				assert.NoFileExists(t, filepath.Join(dst, "refs/main"))
				return
			}
			require.NoError(t, err)
			assert.Contains(t, inst.Environ(), "LLAMA_CACHE="+filepath.Join(dir, "hf"))
			if tc.cached && !tc.conflict {
				require.NoError(t, os.RemoveAll(filepath.Dir(filepath.Dir(old))))
				_, err = Install(t.Context(), installOpts)
				require.NoError(t, err)
				status, err := Inspect(t.Context(), opts)
				require.NoError(t, err)
				assert.Zero(t, status.DownloadBytes)
			}
			path, err := os.ReadFile(os.Getenv("KIT_MODEL_REPORT"))
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(dst, "snapshots/abc/model.gguf"), string(path))
			commit, err := os.ReadFile(filepath.Join(dst, "refs/main"))
			require.NoError(t, err)
			assert.Equal(t, "abc", string(commit))
		})
	}
}

func TestModelCacheEndpoint(t *testing.T) {
	old := isolateHub(t)
	hubModel(t, old, "models--mine--custom", "bert.pooling_type")
	opts, _, _, ready := startupFixture(t, http.StatusOK)
	ready()
	opts.SkipOllama = true
	base, err := Endpoint(t.Context(), opts)
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(filepath.Dir(filepath.Dir(old))))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/fixture?model="+url.QueryEscape("mine/custom"), nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(opts.DataDir, "hf/models--mine--custom/snapshots/abc/model.gguf"), string(data))
}

func TestModelCacheSnapshots(t *testing.T) {
	isolateHub(t)
	root := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", root)
	old := filepath.Join(root, "huggingface/hub")
	dir := t.TempDir()
	dst := filepath.Join(dir, "hf")
	require.NoError(t, os.MkdirAll(old, 0o700))
	repo := filepath.Join(old, "models--mine--split")
	linkErr := os.Symlink(t.TempDir(), repo)
	if runtime.GOOS != "windows" {
		require.NoError(t, linkErr)
	}
	hubModel(t, old, "models--mine--split", strings.Repeat("x", 64<<10)+".pooling_type")
	if linkErr == nil {
		require.NoError(t, os.Symlink("gone", filepath.Join(repo, "refs/z")))
		require.NoError(t, os.Symlink("other.gguf", filepath.Join(repo, "snapshots/abc/other.gguf")))
	}
	hubFile(t, old, "models--mine--split/snapshots/abc/second.gguf", "part two")
	hubFile(t, old, "models--mine--split/snapshots/abc/config.json", "metadata")
	hubFile(t, old, "models--mine--split/snapshots/old/other.gguf", ".pooling_type")
	hubFile(t, dst, "models--mine--split/refs/main", "abc")
	hubModel(t, old, "models--mine--chat", "chat")
	hubModel(t, old, "models--Qwen--Qwen3-VL-2B-Instruct-GGUF", "vision")
	const ocrRepo = "models--ggml-org--GLM-OCR-GGUF"
	hubModel(t, old, ocrRepo, "reader")
	hubFile(t, old, ocrRepo+"/snapshots/abc/mmproj.gguf", "projector")
	require.NoError(t, keepModels(t.Context(), dir))
	assert.FileExists(t, filepath.Join(dst, "models--mine--split/snapshots/abc/model.gguf"))
	assert.FileExists(t, filepath.Join(dst, "models--mine--split/snapshots/abc/second.gguf"))
	assert.NoFileExists(t, filepath.Join(dst, "models--mine--split/snapshots/abc/config.json"))
	assert.NoDirExists(t, filepath.Join(dst, "models--mine--split/snapshots/old"))
	assert.NoDirExists(t, filepath.Join(dst, "models--mine--chat"))
	assert.FileExists(t, filepath.Join(dst, ocrRepo, "snapshots/abc/model.gguf"))
	assert.FileExists(t, filepath.Join(dst, ocrRepo, "snapshots/abc/mmproj.gguf"))
	assert.FileExists(t, filepath.Join(dst, "models--Qwen--Qwen3-VL-2B-Instruct-GGUF/snapshots/abc/model.gguf"))
}

func TestModelCacheLinkedSnapshot(t *testing.T) {
	old := isolateHub(t)
	dir := t.TempDir()
	repo := filepath.Join(old, graniteRepo)
	hubFile(t, repo, "refs/main", "abc")
	hubFile(t, repo, "snapshots/real/model.gguf", "bert.pooling_type")
	err := os.Symlink(filepath.Join(repo, "snapshots/real"), filepath.Join(repo, "snapshots/abc"))
	if err != nil && runtime.GOOS == "windows" {
		t.Skip(err)
	}
	require.NoError(t, err)
	require.NoError(t, keepModels(t.Context(), dir))
	assert.FileExists(t, filepath.Join(dir, "hf", graniteRepo, "snapshots/abc/model.gguf"))
	assert.FileExists(t, filepath.Join(dir, "hf", graniteRepo, "refs/main"))
}

func TestModelCacheUnreadableSibling(t *testing.T) {
	old := isolateHub(t)
	dir := t.TempDir()
	hubModel(t, old, graniteRepo, "bert.pooling_type")
	path := hubFile(t, filepath.Join(old, graniteRepo), "snapshots/abc/first.gguf", "other")
	require.NoError(t, os.Chmod(path, 0))
	if _, err := os.ReadFile(path); err == nil {
		t.Skip("file remains readable")
	}
	require.NoError(t, keepModels(t.Context(), dir))
	assert.NoFileExists(t, filepath.Join(dir, "hf", graniteRepo, "snapshots/abc/first.gguf"))
	assert.FileExists(t, filepath.Join(dir, "hf", graniteRepo, "snapshots/abc/model.gguf"))
	assert.FileExists(t, filepath.Join(dir, "hf", graniteRepo, "refs/main"))
	t.Run("copy", func(t *testing.T) {
		dir, err := os.MkdirTemp("/dev/shm", "model-cache-*") //nolint:usetesting // Needs another filesystem.
		if err != nil {
			t.Skip("no shared memory filesystem", err)
		}
		t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
		if os.Link(path, filepath.Join(dir, "probe")) == nil {
			t.Skip("hard links work across these folders")
		}
		require.NoError(t, keepModels(t.Context(), dir))
		assert.FileExists(t, filepath.Join(dir, "hf", graniteRepo, "snapshots/abc/model.gguf"))
		assert.FileExists(t, filepath.Join(dir, "hf", graniteRepo, "refs/main"))
	})
}

func TestModelCacheOverrides(t *testing.T) {
	old := isolateHub(t)
	hubModel(t, old, graniteRepo, ".pooling_type")
	for _, k := range []string{"LLAMA_CACHE", "HF_HUB_CACHE", "HUGGINGFACE_HUB_CACHE", "HF_HOME"} {
		t.Run(k, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(k, t.TempDir())
			require.NoError(t, keepModels(t.Context(), dir))
			assert.Nil(t, Installation{DataDir: dir}.Environ())
			assert.NoDirExists(t, filepath.Join(dir, "hf"))
		})
	}
}

func TestModelCacheCopy(t *testing.T) {
	dir := t.TempDir()
	src := hubFile(t, dir, "src", "original")
	dst := filepath.Join(dir, "dst")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, copyModel(ctx, src, dst), context.Canceled)
	assert.NoFileExists(t, dst)
	require.NoError(t, copyModel(t.Context(), src, dst))
	hubFile(t, dir, "src", "changed")
	require.NoError(t, copyModel(t.Context(), src, dst))
	data, err := os.ReadFile(dst)
	require.NoError(t, err)
	assert.Equal(t, "original", string(data))
}
