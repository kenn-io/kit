package embedlocal

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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

func hubModel(t *testing.T, hub, repo, contents string) string {
	t.Helper()
	root := filepath.Join(hub, repo)
	hubFile(t, root, "refs/main", "abc")
	return hubFile(t, root, "snapshots/abc/model.gguf", contents)
}

// Both fake server modes look up the requested snapshot when asked.
func fixtureModel(ref string, offline bool) (string, error) {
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

func TestModelCacheInstall(t *testing.T) {
	for _, tc := range []struct {
		name, linkTarget  string
		conflict, blocked bool
	}{
		{name: "cache cleanup"},
		{name: "different revision", conflict: true},
		{name: "cannot carry", blocked: true},
		{name: "another quantization missing", linkTarget: "gone"},
		{name: "another quantization loops", linkTarget: "other.gguf"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := isolateHub(t)
			dir := t.TempDir()
			stageSelfBundle(t, dir)
			src := hubModel(t, old, graniteRepo, "bert.pooling_type")
			dst := filepath.Join(dir, "hf", graniteRepo)
			if tc.linkTarget != "" {
				if err := os.Symlink(tc.linkTarget, filepath.Join(filepath.Dir(src), "other.gguf")); err != nil {
					t.Skip(err)
				}
			}
			if tc.conflict {
				hubFile(t, dst, "refs/main", "new")
			}
			if tc.blocked {
				hubFile(t, dst, "snapshots", "blocked")
			}
			opts := Options{DataDir: dir, Model: Granite30MModel}
			status, err := Inspect(t.Context(), opts)
			require.NoError(t, err)
			if !tc.blocked && !tc.conflict {
				assert.NoDirExists(t, dst)
			}
			var confirmed int64
			installOpts := InstallOptions{DataDir: dir, Model: Granite30MModel, Confirm: func(_ context.Context, n int64) (bool, error) {
				confirmed = n
				return false, nil
			}}
			inst, err := Install(t.Context(), installOpts)
			assert.Equal(t, status.DownloadBytes, confirmed)
			if tc.conflict {
				require.Error(t, err)
				assert.Equal(t, int64(granite30MDownloadBytes), confirmed)
				data, err := os.ReadFile(filepath.Join(dst, "refs/main"))
				require.NoError(t, err)
				assert.Equal(t, "new", string(data))
				return
			}
			assert.Zero(t, confirmed)
			if tc.blocked {
				require.ErrorContains(t, err, "snapshots")
				assert.NoFileExists(t, filepath.Join(dst, "refs/main"))
				return
			}
			require.NoError(t, err)
			assert.Contains(t, inst.Environ(), "LLAMA_CACHE="+filepath.Join(dir, "hf"))
			assert.FileExists(t, src)
			require.NoError(t, os.RemoveAll(filepath.Dir(filepath.Dir(old))))
			installOpts.Confirm = nil
			_, err = Install(t.Context(), installOpts)
			require.NoError(t, err)
			status, err = Inspect(t.Context(), opts)
			require.NoError(t, err)
			assert.Zero(t, status.DownloadBytes)
			path, err := os.ReadFile(os.Getenv("KIT_MODEL_REPORT"))
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(dst, "snapshots/abc/model.gguf"), string(path))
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
	hubModel(t, old, "models--mine--split", strings.Repeat("x", 2<<20)+".pooling_type")
	hubFile(t, old, "models--mine--split/snapshots/abc/second.gguf", "part two")
	hubFile(t, old, "models--mine--split/snapshots/abc/config.json", "metadata")
	hubFile(t, old, "models--mine--split/snapshots/old/other.gguf", ".pooling_type")
	hubFile(t, dst, "models--mine--split/refs/main", "abc")
	hubModel(t, old, "models--mine--chat", "chat")
	hubModel(t, old, "models--Qwen--Qwen3-VL-2B-Instruct-GGUF", "vision")
	require.NoError(t, keepModels(t.Context(), dir))
	assert.FileExists(t, filepath.Join(dst, "models--mine--split/snapshots/abc/model.gguf"))
	assert.FileExists(t, filepath.Join(dst, "models--mine--split/snapshots/abc/second.gguf"))
	assert.NoFileExists(t, filepath.Join(dst, "models--mine--split/snapshots/abc/config.json"))
	assert.NoDirExists(t, filepath.Join(dst, "models--mine--split/snapshots/old"))
	assert.NoDirExists(t, filepath.Join(dst, "models--mine--chat"))
	assert.FileExists(t, filepath.Join(dst, "models--Qwen--Qwen3-VL-2B-Instruct-GGUF/snapshots/abc/model.gguf"))
}

func TestModelCacheOverrides(t *testing.T) {
	old := isolateHub(t)
	hubModel(t, old, graniteRepo, ".pooling_type")
	for _, k := range []string{"LLAMA_CACHE", "HF_HUB_CACHE", "HUGGINGFACE_HUB_CACHE", "HF_HOME"} {
		t.Run(k, func(t *testing.T) {
			chosen, dir := t.TempDir(), t.TempDir()
			t.Setenv(k, chosen)
			require.NoError(t, keepModels(t.Context(), dir))
			assert.Nil(t, Installation{DataDir: dir}.Environ())
			assert.NoDirExists(t, filepath.Join(dir, "hf"))
			entries, err := os.ReadDir(chosen)
			require.NoError(t, err)
			assert.Empty(t, entries)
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

func TestModelCacheDownload(t *testing.T) {
	for _, scenario := range []string{"shared", "different revision", "copy fails", "unrelated repository fails"} {
		t.Run(scenario, func(t *testing.T) {
			old := isolateHub(t)
			dir := t.TempDir()
			stageSelfBundle(t, dir)
			dst := filepath.Join(dir, "hf", graniteRepo)
			switch scenario {
			case "different revision":
				hubFile(t, dst, "refs/main", "previous")
			case "unrelated repository fails":
				hubFile(t, old, "models--other--model/refs", "not a directory")
			case "copy fails":
				hubFile(t, dst, "snapshots", "blocked")
			}
			_, err := Install(t.Context(), InstallOptions{
				DataDir: dir, Model: Granite30MModel,
				Confirm: func(context.Context, int64) (bool, error) { return true, nil },
			})
			// A server started before the update still uses the default cache.
			assert.FileExists(t, filepath.Join(old, graniteRepo, "snapshots/abc/model.gguf"))
			if scenario == "copy fails" {
				require.ErrorContains(t, err, "snapshots")
				return
			}
			require.NoError(t, err)
			used, err := os.ReadFile(os.Getenv("KIT_MODEL_REPORT"))
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(dst, "snapshots/abc/model.gguf"), string(used))
			commit, err := os.ReadFile(filepath.Join(dst, "refs/main"))
			require.NoError(t, err)
			assert.Equal(t, "abc", string(commit))
		})
	}
}

func TestModelCacheLinkedRepoAndBrokenRefs(t *testing.T) {
	for _, scenario := range []string{"linked repo", "broken ref", "broken snapshot"} {
		t.Run(scenario, func(t *testing.T) {
			old := isolateHub(t)
			dir := t.TempDir()
			hubModel(t, old, graniteRepo, "bert.pooling_type")
			repo := filepath.Join(old, graniteRepo)
			var target, link string
			switch scenario {
			case "linked repo":
				target, link = filepath.Join(filepath.Dir(old), "external"), repo
				require.NoError(t, os.Rename(repo, target))
			case "broken ref":
				target, link = "gone", filepath.Join(repo, "refs/z")
			case "broken snapshot":
				hubFile(t, repo, "refs/z", "bad")
				link = filepath.Join(repo, "snapshots/bad/model.gguf")
				require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o700))
				target = "model.gguf"
			}
			if err := os.Symlink(target, link); err != nil {
				t.Skip(err)
			}
			require.NoError(t, keepModels(t.Context(), dir))
			t.Setenv("LLAMA_CACHE", filepath.Join(dir, "hf"))
			_, err := fixtureModel(Granite30MModel, true)
			require.NoError(t, err)
		})
	}
}
