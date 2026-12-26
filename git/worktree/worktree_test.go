package gitworktree

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gitcmd "go.kenn.io/kit/git/cmd"
	gitenv "go.kenn.io/kit/git/env"
	gittest "go.kenn.io/kit/git/test"
	"go.kenn.io/kit/hometest"
)

func TestCreateCanceledDuringCheckout(t *testing.T) {
	repo := gittest.NewRepoWithCommit(t)
	repo.CommitFile(".gitattributes", "base.txt filter=slow\n", "filter checkout")
	marker := filepath.Join(t.TempDir(), "started")
	t.Setenv("FILTER_STARTED", marker)
	repo.Config("filter.slow.smudge", `touch "$FILTER_STARTED" && sleep 30`)

	ctx, cancel := context.WithCancel(t.Context())
	parent := t.TempDir()
	done := make(chan error, 1)
	go func() {
		_, err := Create(ctx, repo.Root, "HEAD", Options{ParentDir: parent})
		done <- err
	}()
	started := assert.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, 10*time.Second, 10*time.Millisecond)
	cancel()
	err := <-done
	if started {
		require.Error(t, err)
		assert.Len(t, ParsePorcelain(repo.Run("worktree", "list", "--porcelain")), 1)
	}
}

func TestCreateCaptureAndApplyPatch(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	repo := gittest.NewRepoWithCommit(t)
	repo.Config("core.autocrlf", "false")

	wt, err := Create(ctx, repo.Root, "HEAD", Options{ParentDir: t.TempDir()})
	if err != nil {
		require.FailNow(err.Error())
	}
	t.Cleanup(func() { _ = wt.Close(ctx) })

	if err := os.WriteFile(filepath.Join(wt.Dir, "base.txt"), []byte("changed\n"), 0o644); err != nil {
		require.FailNow(err.Error())
	}
	patch, err := wt.CapturePatch(ctx)
	if err != nil {
		require.FailNow(err.Error())
	}
	if patch == "" {
		require.FailNow("expected non-empty patch")
	}
	if err := CheckPatch(ctx, repo.Root, patch); err != nil {
		require.FailNow(fmt.Sprintf("patch should apply cleanly: %v", err))
	}
	if err := ApplyPatch(ctx, repo.Root, patch); err != nil {
		require.FailNow(err.Error())
	}
	got, err := os.ReadFile(filepath.Join(repo.Root, "base.txt"))
	if err != nil {
		require.FailNow(err.Error())
	}
	if string(got) != "changed\n" {
		require.FailNow(fmt.Sprintf("base.txt = %q, want changed", got))
	}
	err = CheckPatch(ctx, repo.Root, patch)
	require.Error(err, "patch should conflict after being applied")
	require.ErrorAs(err, new(*PatchConflictError))
}

func TestCapturePatchIncludesFilesOutsideSparseCheckout(t *testing.T) {
	t.Parallel()
	repo := gittest.NewRepoWithCommit(t)
	repo.CommitFile("app/a.txt", "a\n", "add app")
	repo.CommitFile("lib/b.txt", "b\n", "add lib")
	repo.Run("sparse-checkout", "set", "app")
	wt := newTestWorktree(t, repo, Options{})

	require.NoError(t, os.MkdirAll(filepath.Join(wt.Dir, "lib"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "lib", "b.txt"), []byte("changed\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "lib", "new.txt"), []byte("new\n"), 0o644))
	patch, err := wt.CapturePatch(t.Context())

	require.NoError(t, err)
	assert.Contains(t, patch, "+changed")
	assert.Contains(t, patch, "b/lib/new.txt")
}

func TestCapturePatchRejectsUncommittedSubmoduleChanges(t *testing.T) {
	t.Parallel()
	for name, file := range map[string]string{"modified": "base.txt", "untracked": "new.txt"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := gittest.NewRepoWithCommit(t)
			dep := gittest.NewRepoWithCommit(t)
			repo.Run("-c", "protocol.file.allow=always", "submodule", "add", "file://"+filepath.ToSlash(dep.Root), "my dep")
			repo.Run("commit", "-m", "add submodule")
			wt := newTestWorktree(t, repo, Options{InitSubmodules: true})
			_, err := gitcmd.New().Output(t.Context(), filepath.Join(wt.Dir, "my dep"), "config", "status.showUntrackedFiles", "no")
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "base.txt"), []byte("changed\n"), 0o644))
			patch, err := wt.CapturePatch(t.Context())
			require.NoError(t, err, "a clean submodule must not block capture")
			require.Contains(t, patch, "+changed")

			require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "my dep", file), []byte("edit\n"), 0o644))
			_, err = wt.CapturePatch(t.Context())
			require.ErrorContains(t, err, `"my dep"`)

			entry := "160000 " + dep.Head() + " %d\tmy dep\n"
			conflict := fmt.Sprintf("0 "+strings.Repeat("0", 40)+"\tmy dep\n"+entry+entry+entry, 1, 2, 3)
			_, _, err = gitcmd.New().Run(t.Context(), wt.Dir, strings.NewReader(conflict), "update-index", "--index-info")
			require.NoError(t, err)
			_, err = wt.CapturePatch(t.Context())
			require.ErrorContains(t, err, `"my dep"`, "a conflicted submodule can hold uncommitted files too")
		})
	}
}

func TestApplyPatchFromSubfolderKeepsWholePatch(t *testing.T) {
	t.Parallel()
	repo := gittest.NewRepoWithCommit(t)
	repo.Config("core.autocrlf", "false")
	repo.Config("apply.whitespace", "fix")
	repo.CommitFile("sub/b.txt", "b\n", "add sub")
	repo.WriteFile("base.txt", "changed  \n")
	repo.WriteFile("sub/b.txt", "changed\n")
	patch, _, err := repo.RunRaw("diff", "--binary")
	require.NoError(t, err)
	repo.Checkout("--", ".")
	sub := filepath.Join(repo.Root, "sub")

	require.NoError(t, ApplyPatch(t.Context(), sub, string(patch)))

	assertFile(t, repo, "base.txt", "changed  \n")
	assertFile(t, repo, "sub/b.txt", "changed\n")
	repo.Checkout("--", "sub")
	require.ErrorAs(t, CheckPatch(t.Context(), sub, string(patch)), new(*PatchConflictError),
		"base.txt conflicts although it is outside sub")
}

func TestApplyPatchToCRLFCheckoutFromUserConfig(t *testing.T) {
	for _, tc := range []struct{ name, file, config string }{
		{"home", ".gitconfig", "[core]\n\tautocrlf = true\n"},
		{"chosen file", "chosen", "[core]\n\tautocrlf = true\n"},
		{"key without value", ".gitconfig", "[core]\n\tautocrlf\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := hometest.Isolate(t)
			config := filepath.Join(home, tc.file)
			require.NoError(t, os.WriteFile(config, []byte(tc.config), 0o600))
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Setenv("GIT_CONFIG_GLOBAL", config)
			if tc.file == ".gitconfig" {
				require.NoError(t, os.Unsetenv("GIT_CONFIG_GLOBAL"))
			}
			testApplyPatchToCRLFCheckout(t)
		})
	}
}

func testApplyPatchToCRLFCheckout(t *testing.T) {
	t.Helper()
	repo := gittest.NewRepoWithCommit(t)
	repo.WriteFile("base.txt", "changed\n")
	patch, _, err := repo.RunRaw("diff", "--binary")
	require.NoError(t, err)
	repo.WriteFile("base.txt", "base\r\n")

	require.NoError(t, CheckPatch(t.Context(), repo.Root, string(patch)))
	require.NoError(t, ApplyPatch(t.Context(), repo.Root, string(patch)))

	assertFile(t, repo, "base.txt", "changed\r\n")
}

func newTestWorktree(t *testing.T, repo *gittest.Repo, opts Options) *Worktree {
	t.Helper()
	opts.ParentDir = t.TempDir()
	wt, err := Create(t.Context(), repo.Root, "HEAD", opts)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, wt.Close(context.Background())) //nolint:usetesting // Cleanup runs after the test context is canceled.
	})
	return wt
}

func assertFile(t *testing.T, repo *gittest.Repo, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(repo.Root, name))
	require.NoError(t, err)
	assert.Equal(t, want, string(got), name)
}

func TestGitmodulesFileProtocolDetection(t *testing.T) {
	tests := []struct {
		line string
		want bool
	}{
		{`url = "../local.git"`, true},
		{`url = file:///tmp/local.git`, true},
		{`url = https://github.com/acme/widget.git`, false},
		{`path = deps/widget`, false},
	}
	for _, tt := range tests {
		url, ok := ParseGitmodulesURL(tt.line)
		got := ok && IsFileProtocolURL(url)
		if got != tt.want {
			require.FailNow(t, fmt.Sprintf("line %q got %v want %v", tt.line, got, tt.want))
		}
	}
}

func traceRunner(t *testing.T) (gitcmd.Runner, func() [][]string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trace.json")
	runner := gitcmd.New()
	runner.DisableSafeDirectoryForward = true
	runner.StripEnv = false
	runner.Env = append(gitenv.StripAll(os.Environ()), "GIT_TRACE2_EVENT="+path)
	t.Cleanup(func() {
		if t.Failed() {
			data, err := os.ReadFile(path)
			t.Logf("Git trace (read error: %v):\n%s", err, data)
		}
	})
	return runner, func() [][]string {
		t.Helper()
		file, err := os.Open(path)
		require.NoError(t, err)
		defer file.Close()
		var commands [][]string
		scanner := bufio.NewScanner(file)
		for scanner.Scan() {
			var event struct {
				Event string   `json:"event"`
				Argv  []string `json:"argv"`
			}
			require.NoError(t, json.Unmarshal(scanner.Bytes(), &event))
			if event.Event == "start" && len(event.Argv) > 0 {
				commands = append(commands, event.Argv[1:])
			}
		}
		require.NoError(t, scanner.Err())
		return commands
	}
}

func TestCreatePlainRepoGitStarts(t *testing.T) { //nolint:tparallel // Subtests share a repository.
	t.Parallel()
	repo := gittest.NewRepoWithCommit(t)
	sha := repo.Head()
	for _, tc := range []struct {
		name  string
		setup bool
		base  string
	}{
		{name: "setup enabled", setup: true},
		{name: "resolved base", setup: true, base: sha},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner, starts := traceRunner(t)
			wt, err := Create(t.Context(), repo.Root, "HEAD", Options{ParentDir: t.TempDir(), InitSubmodules: tc.setup, PullLFS: tc.setup, BaseSHA: tc.base, Runner: runner})
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, wt.Close(context.Background())) //nolint:usetesting // Cleanup runs after the test context is canceled.
			})
			commands := starts()
			t.Logf("plain repo Git starts: %d", len(commands))
			for _, args := range commands {
				require.NotContains(t, args, "submodule")
				if tc.base != "" {
					require.NotContains(t, args, "rev-parse")
				}
			}
		})
	}
}

func TestCreateSubmodules(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"nested", "missing gitmodules", "defaults"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			repo := gittest.NewRepoWithCommit(t)
			dep := gittest.NewRepoWithCommit(t)
			if name == "nested" {
				nested := gittest.NewRepoWithCommit(t)
				dep.Run("-c", "protocol.file.allow=always", "submodule", "add", "file://"+filepath.ToSlash(nested.Root), "nested")
				dep.Run("commit", "-am", "add nested submodule")
			}
			if name == "missing gitmodules" {
				repo.Run("update-index", "--add", "--cacheinfo", "160000,"+dep.Head()+",dep")
			} else {
				repo.Run("-c", "protocol.file.allow=always", "submodule", "add", "file://"+filepath.ToSlash(dep.Root), "dep")
			}
			repo.Run("commit", "-m", "add submodule")
			runner, starts := traceRunner(t)
			parent := t.TempDir()
			wt, err := Create(t.Context(), repo.Root, "HEAD", Options{ParentDir: parent, InitSubmodules: name != "defaults", Runner: runner})
			if name == "missing gitmodules" {
				require.ErrorContains(t, err, "git submodule update")
				entries, readErr := os.ReadDir(parent)
				require.NoError(t, readErr)
				require.Empty(t, entries)
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, wt.Close(context.Background())) //nolint:usetesting // Cleanup runs after the test context is canceled.
			})
			commands := starts()
			if name == "defaults" {
				for _, args := range commands {
					require.NotContains(t, args, "submodule")
				}
				require.NoFileExists(t, filepath.Join(wt.Dir, "dep", "base.txt"))
				return
			}
			require.FileExists(t, filepath.Join(wt.Dir, "dep", "base.txt"))
			if name == "nested" {
				entries, readErr := os.ReadDir(filepath.Join(wt.Dir, "dep", "nested"))
				require.NoError(t, readErr)
				require.Empty(t, entries)
			}
		})
	}
}

func TestCreateLFS(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"tracked file", "unmatched attributes", "missing git-lfs"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if name == "missing git-lfs" && runtime.GOOS == "windows" {
				t.Skip("Git for Windows adds bundled git-lfs to PATH")
			}
			repo := gittest.NewRepoWithCommit(t)
			_, _, lfsErr := repo.RunRaw("lfs", "version")
			if name == "tracked file" {
				if lfsErr != nil {
					t.Skip("git-lfs is unavailable")
				}
				repo.Run("lfs", "install", "--local")
				repo.Run("lfs", "track", "*.bin")
				repo.Run("add", ".gitattributes")
				repo.Run("commit", "-m", "add LFS attributes")
			} else {
				repo.CommitFile(".gitattributes", "*.bin filter=lfs\n", "add LFS attributes")
			}
			if name != "unmatched attributes" {
				repo.CommitFile("data.bin", "ordinary data\n", "add matching file")
				if name == "tracked file" {
					require.Contains(t, repo.Run("show", "HEAD:data.bin"), "version https://git-lfs.github.com/spec/v1\n")
				}
			}
			runner, starts := traceRunner(t)
			// Leave pointers during checkout so PullLFS must hydrate the file.
			runner = runner.WithEnv(append(runner.Env, "GIT_LFS_SKIP_SMUDGE=1"))
			if name == "missing git-lfs" {
				runner = runner.WithEnv(append(runner.Env, "PATH="+t.TempDir()))
			}
			_, _, versionErr := runner.Run(t.Context(), repo.Root, nil, "lfs", "version")
			if name == "missing git-lfs" {
				require.Error(t, versionErr)
			}
			before := len(starts())
			wt, err := Create(t.Context(), repo.Root, "HEAD", Options{ParentDir: t.TempDir(), PullLFS: true, Runner: runner})
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, wt.Close(context.Background())) //nolint:usetesting // Cleanup runs after the test context is canceled.
			})
			var env, pull bool
			for _, args := range starts()[before:] {
				for i := 0; i+1 < len(args); i++ {
					if args[i] == "lfs" {
						env = env || args[i+1] == "env"
						pull = pull || args[i+1] == "pull"
					}
				}
			}
			require.Equal(t, name != "unmatched attributes", env)
			require.Equal(t, name == "tracked file", pull)
			if name == "tracked file" {
				data, readErr := os.ReadFile(filepath.Join(wt.Dir, "data.bin"))
				require.NoError(t, readErr)
				require.Equal(t, "ordinary data\n", string(data))
			}
		})
	}
}

func TestCreateResolvedBaseAfterRefMoves(t *testing.T) {
	t.Parallel()
	repo := gittest.NewRepoWithCommit(t)
	sha := repo.Head()
	repo.CommitFile("base.txt", "advanced\n", "advance main after resolution")

	wt, err := Create(t.Context(), repo.Root, "main", Options{ParentDir: t.TempDir(), BaseSHA: sha})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, wt.Close(context.Background())) //nolint:usetesting // Cleanup runs after the test context is canceled.
	})
	require.Equal(t, sha, wt.ResolveBaseSHA(t.Context()))
}

func TestCreateResolvesSymbolicRefs(t *testing.T) {
	t.Parallel()
	repo := gittest.NewRepoWithCommit(t)
	runner, starts := traceRunner(t)
	wt, err := Create(t.Context(), repo.Root, "HEAD", Options{ParentDir: t.TempDir(), Runner: runner})
	require.NoError(t, err)
	require.Equal(t, repo.Head(), wt.BaseSHA)
	require.True(t, slices.ContainsFunc(starts(), func(args []string) bool {
		return slices.Contains(args, "rev-parse")
	}))
	require.NoError(t, wt.Close(t.Context()))
}

func TestInitSubmodulesKeepsCredentialsOnParentServers(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	serve := func(private string) (*httptest.Server, *atomic.Bool) {
		var gotCredentials atomic.Bool
		files := http.FileServer(http.Dir(root))
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _, ok := r.BasicAuth()
			if ok {
				gotCredentials.Store(true)
			}
			if !ok && strings.HasPrefix(r.URL.Path, private) {
				w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			files.ServeHTTP(w, r)
		}))
		t.Cleanup(server.Close)
		return server, &gotCredentials
	}
	own, ownGot := serve("/")
	other, otherGot := serve("/nested")
	publish := func(repo *gittest.Repo, name string) {
		bare := filepath.Join(root, name)
		repo.Run("clone", "--bare", repo.Root, bare)
		repo.Run("--git-dir="+bare, "update-server-info")
	}
	addSubmodule := func(repo *gittest.Repo, name, url, head string) {
		repo.Run("config", "-f", ".gitmodules", "submodule."+name+".path", name)
		repo.Run("config", "-f", ".gitmodules", "submodule."+name+".url", url)
		repo.Run("update-index", "--add", "--cacheinfo", "160000,"+head+","+name)
	}

	nested := gittest.NewRepoWithCommit(t)
	publish(nested, "nested")
	dep := gittest.NewRepoWithCommit(t)
	addSubmodule(dep, "a-own", own.URL+"/nested", nested.Head())
	addSubmodule(dep, "b-other", other.URL+"/nested", nested.Head())
	dep.Run("add", ".gitmodules")
	dep.Run("commit", "-m", "add nested submodules")
	publish(dep, "dep")
	repo := gittest.NewRepoWithCommit(t)
	addSubmodule(repo, "dep", other.URL+"/dep", dep.Head())
	repo.Run("add", ".gitmodules")
	repo.Run("commit", "-m", "add submodule")
	repo.Run("remote", "add", "origin", own.URL+"/repo")

	_, err := Create(t.Context(), repo.Root, "HEAD", Options{
		ParentDir: t.TempDir(), InitSubmodules: true, Runner: gitcmd.New().WithBasicAuth("alice", "secret-token"),
	})
	require.ErrorContains(t, err, "b-other")
	assert.True(t, ownGot.Load(), "the parent's server must get the credentials for a nested submodule")
	assert.False(t, otherGot.Load(), "a server that only .gitmodules names must not get the credentials")
}

func TestListSubmodulePathsPreservesLiteralNamesWithoutShellExpansion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		subPath string
		unix    bool
	}{
		{name: "spaces", subPath: "deps with spaces"},
		{name: "glob", subPath: "e*", unix: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if tc.unix && runtime.GOOS == "windows" {
				t.Skip("glob characters are not valid Windows path names")
			}
			repo := gittest.NewRepoWithCommit(t)
			dep := gittest.NewRepoWithCommit(t)
			dep.CommitFile("emb", "marker\n", "add filename matching glob")
			repo.Run("-c", "protocol.file.allow=always", "submodule", "add", "file://"+filepath.ToSlash(dep.Root), tc.subPath)
			repo.Run("commit", "-m", "add submodule")

			wt, err := Create(t.Context(), repo.Root, "HEAD", Options{ParentDir: t.TempDir(), InitSubmodules: true})
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, wt.Close(context.Background())) //nolint:usetesting // Cleanup runs after the test context is canceled.
			})

			paths, err := ListSubmodulePaths(t.Context(), gitcmd.New(), wt.Dir)
			require.NoError(t, err)
			require.Equal(t, []string{tc.subPath}, paths)
			require.FileExists(t, filepath.Join(wt.Dir, tc.subPath, "emb"))
		})
	}
}

func TestCreateTreatsDashPrefixedRefAsRefNotOption(t *testing.T) {
	t.Parallel()
	repo := gittest.NewRepoWithCommit(t)
	// Without "--", git parses "--force" as a flag alongside "--detach" and
	// creates a worktree on HEAD; with "--", git treats it as a ref name.
	_, err := Create(t.Context(), repo.Root, "--force", Options{ParentDir: t.TempDir()})
	require.ErrorContains(t, err, "invalid reference")
}
