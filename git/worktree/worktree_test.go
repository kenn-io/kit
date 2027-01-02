package gitworktree

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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

// TestMain hides the developer's Git config, because ApplyPatch follows its
// line-ending settings.
func TestMain(m *testing.M) {
	if addr := os.Getenv("KIT_TEST_APPLY_GATE_ADDR"); addr != "" {
		os.Exit(runApplyGateWrapper(addr, os.Getenv("KIT_TEST_REAL_GIT"), os.Args[1:]))
	}
	for key, value := range map[string]string{
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   filepath.Join(os.TempDir(), "kit-no-such-directory", "gitconfig"),
	} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

func runApplyGateWrapper(addr, realGit string, args []string) int {
	gateAll := os.Getenv("KIT_TEST_APPLY_GATE_ALL") == "1"
	if gateAll || slices.Contains(args, "apply") {
		conn, err := (&net.Dialer{}).DialContext(context.Background(), "tcp", addr)
		if err != nil {
			return 2
		}
		if gateAll {
			_, _ = io.WriteString(conn, strings.Join(args, " ")+"\n")
		}
		_, _ = io.Copy(io.Discard, conn)
		_ = conn.Close()
	}
	cmd := exec.CommandContext(context.Background(), realGit, args...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return exitErr.ExitCode()
		}
		return 1
	}
	return 0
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
	for _, name := range []string{"tracked file", "unmatched attributes", "missing git-lfs", "missing content"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if name == "missing git-lfs" && runtime.GOOS == "windows" {
				t.Skip("Git for Windows adds bundled git-lfs to PATH")
			}
			repo := gittest.NewRepoWithCommit(t)
			_, _, lfsErr := repo.RunRaw("lfs", "version")
			if name == "tracked file" || name == "missing content" {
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
			if name == "missing content" {
				require.NoError(t, os.RemoveAll(filepath.Join(repo.GitDir, "lfs")))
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
			if name == "missing content" {
				require.ErrorContains(t, err, "git lfs pull")
				return
			}
			require.NoError(t, err)
			t.Cleanup(func() {
				require.NoError(t, wt.Close(context.Background())) //nolint:usetesting // Cleanup runs after the test context is canceled.
			})
			var version, pull bool
			for _, args := range starts()[before:] {
				for i := 0; i+1 < len(args); i++ {
					if args[i] == "lfs" {
						version = version || args[i+1] == "version"
						pull = pull || args[i+1] == "pull"
					}
				}
			}
			require.Equal(t, name != "unmatched attributes", version)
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
	nested := gittest.NewRepoWithCommit(t)
	dep := gittest.NewRepoWithCommit(t)
	files := http.NewServeMux()
	files.Handle("/nested/", http.StripPrefix("/nested/", http.FileServer(http.Dir(nested.GitDir))))
	files.Handle("/dep/", http.StripPrefix("/dep/", http.FileServer(http.Dir(dep.GitDir))))
	serve := func(private string) (*httptest.Server, *atomic.Bool) {
		var gotCredentials atomic.Bool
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
	addSubmodule := func(repo *gittest.Repo, name, url, head string) {
		repo.Run("config", "-f", ".gitmodules", "submodule."+name+".path", name)
		repo.Run("config", "-f", ".gitmodules", "submodule."+name+".url", url)
		repo.Run("update-index", "--add", "--cacheinfo", "160000,"+head+","+name)
	}

	nested.Run("update-server-info")
	addSubmodule(dep, "a-own", own.URL+"/nested", nested.Head())
	addSubmodule(dep, "b-other", other.URL+"/nested", nested.Head())
	dep.Run("add", ".gitmodules")
	dep.Run("commit", "-m", "add nested submodules")
	dep.Run("update-server-info")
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

func TestCloseDeletesReadOnlyFolders(t *testing.T) {
	repo := gittest.NewRepoWithCommit(t)
	wt, err := Create(t.Context(), repo.Root, "HEAD", Options{ParentDir: t.TempDir()})
	require.NoError(t, err)
	outside := t.TempDir()
	require.NoError(t, os.Chmod(outside, 0o500)) //nolint:gosec // The test needs a read-only folder.
	cache := filepath.Join(wt.Dir, "cache")
	require.NoError(t, os.Mkdir(cache, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cache, "go.mod"), nil, 0o400))
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Symlink(outside, filepath.Join(cache, "link")))
	}
	require.NoError(t, os.Chmod(cache, 0o500))       //nolint:gosec // The test needs a read-only folder.
	t.Cleanup(func() { _ = os.Chmod(cache, 0o700) }) //nolint:gosec // Lets the test's own cleanup work when Close fails.

	require.NoError(t, wt.Close(t.Context()))
	assert.NoDirExists(t, wt.Dir)
	assert.NotContains(t, repo.Run("worktree", "list"), filepath.Base(wt.Dir))
	if runtime.GOOS != "windows" {
		info, err := os.Stat(outside)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o500), info.Mode().Perm(), "a linked folder must keep its mode")
	}
}

func newTestWorktree(t *testing.T, repo *gittest.Repo, opts Options) *Worktree {
	t.Helper()
	if opts.ParentDir == "" {
		opts.ParentDir = t.TempDir()
	}
	wt, err := Create(t.Context(), repo.Root, "HEAD", opts)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, wt.Close(context.Background())) //nolint:usetesting // Cleanup runs after the test context is canceled.
	})
	return wt
}

func initNestedRepo(t *testing.T, dir string, withCommit bool) *gittest.Repo {
	t.Helper()
	nested := gittest.NewRepo(t, gittest.Options{
		Dir:           dir,
		InitArgs:      []string{"init", "-b", "main"},
		ConfigureUser: true,
	})
	if withCommit {
		nested.CommitFile("inside.txt", "nested content\n", "nested commit")
	}
	return nested
}

func TestCapturePatchRejectsEmbeddedRepos(t *testing.T) {
	t.Parallel()

	t.Run("untracked repo with commit and recovery", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "base.txt"), []byte("updated\n"), 0o644))
		initNestedRepo(t, filepath.Join(wt.Dir, "pkg"), true)

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"pkg"}, embeddedErr.Paths)
		assert.Contains(t, err.Error(), `"pkg"`)

		// Pre-stage check should leave the worktree index unmutated.
		staged, err := gitcmd.New().Output(ctx, wt.Dir, "diff", "--cached", "--name-only")
		require.NoError(t, err)
		assert.Empty(t, string(staged))

		// Removing the nested .git turns pkg/ into a plain folder whose files are captured.
		require.NoError(t, os.RemoveAll(filepath.Join(wt.Dir, "pkg", ".git")))
		patch, err = wt.CapturePatch(ctx)
		require.NoError(t, err)
		require.NoError(t, ApplyPatch(ctx, repo.Root, patch))

		gotBase, err := os.ReadFile(filepath.Join(repo.Root, "base.txt"))
		require.NoError(t, err)
		assert.Equal(t, "updated\n", string(gotBase))

		gotInside, err := os.ReadFile(filepath.Join(repo.Root, "pkg", "inside.txt"))
		require.NoError(t, err)
		assert.Equal(t, "nested content\n", string(gotInside))
	})

	t.Run("git clone into new folder", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		source := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		_, _, err := gitcmd.New().Run(ctx, wt.Dir, nil, "clone", source.Root, "cloned")
		require.NoError(t, err)

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"cloned"}, embeddedErr.Paths)
	})

	t.Run("unborn repo with and without files", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		withFile := initNestedRepo(t, filepath.Join(wt.Dir, "pkg"), false)
		withFile.WriteFile("draft.txt", "draft\n")
		initNestedRepo(t, filepath.Join(wt.Dir, "empty"), false)

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"empty", "pkg"}, embeddedErr.Paths)
		assert.Contains(t, err.Error(), `"empty"`)
		assert.Contains(t, err.Error(), `"pkg"`)
	})

	t.Run("deep nested paths and spaces", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		initNestedRepo(t, filepath.Join(wt.Dir, "my repo"), true)
		initNestedRepo(t, filepath.Join(wt.Dir, "a", "b", "pkg"), true)

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"a/b/pkg", "my repo"}, embeddedErr.Paths)
	})

	t.Run("nested linked worktree with dot-git file", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		other := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		linkedDir := filepath.Join(wt.Dir, "linked")
		other.Run("worktree", "add", "--detach", linkedDir, "HEAD")
		t.Cleanup(func() {
			_, _, _ = other.Runner.Run(context.Background(), other.Root, nil, "worktree", "remove", "--force", linkedDir) //nolint:usetesting // Cleanup runs after the test context is canceled.
		})

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"linked"}, embeddedErr.Paths)
	})

	t.Run("folder with symlinked dot-git", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		if runtime.GOOS == "windows" {
			t.Skip("creating directory symlinks on Windows requires elevated privileges")
		}
		repo := gittest.NewRepoWithCommit(t)
		other := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		symDir := filepath.Join(wt.Dir, "symgit")
		require.NoError(t, os.MkdirAll(symDir, 0o755))
		require.NoError(t, os.Symlink(other.GitDir, filepath.Join(symDir, ".git")))
		require.NoError(t, os.WriteFile(filepath.Join(symDir, "inside.txt"), []byte("data\n"), 0o644))

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"symgit"}, embeddedErr.Paths)
	})

	t.Run("already staged embedded repo", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		nested := initNestedRepo(t, filepath.Join(wt.Dir, "pkg"), true)
		_, _, err := gitcmd.New().Run(ctx, wt.Dir, nil, "add", "pkg")
		require.NoError(t, err)
		nested.WriteFile("draft.txt", "draft\n")

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"pkg"}, embeddedErr.Paths)
	})

	t.Run("already committed embedded repo in worktree", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		initNestedRepo(t, filepath.Join(wt.Dir, "deep", "pkg"), true)
		runner := gitcmd.New()
		_, _, err := runner.Run(ctx, wt.Dir, nil, "add", "deep/pkg")
		require.NoError(t, err)
		_, _, err = runner.Run(ctx, wt.Dir, nil, "-c", "user.name="+gittest.UserName, "-c", "user.email="+gittest.UserEmail, "commit", "-m", "commit nested repo")
		require.NoError(t, err)

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"deep/pkg"}, embeddedErr.Paths)
	})

	t.Run("staged embedded repo with ignoreSubmodules config", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		repo.Config("diff.ignoreSubmodules", "all")
		wt := newTestWorktree(t, repo, Options{})
		initNestedRepo(t, filepath.Join(wt.Dir, "pkg"), true)
		_, _, err := gitcmd.New().Run(ctx, wt.Dir, nil, "add", "pkg")
		require.NoError(t, err)

		for _, base := range []string{wt.BaseSHA, ""} {
			wt.BaseSHA = base
			_, err := wt.CapturePatch(ctx)
			var embeddedErr *EmbeddedRepoError
			require.ErrorAs(t, err, &embeddedErr, "base %q", base)
			assert.Equal(t, []string{"pkg"}, embeddedErr.Paths)
		}
	})

	t.Run("non-exact gitmodules path is rejected", func(t *testing.T) {
		t.Parallel()
		for _, rawPath := range []string{"./pkg", "pkg/", "./pkg/"} {
			t.Run(rawPath, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				repo := gittest.NewRepoWithCommit(t)
				wt := newTestWorktree(t, repo, Options{})

				gm := fmt.Sprintf("[submodule \"pkg\"]\n\tpath = %s\n\turl = https://example.com/pkg.git\n", rawPath)
				require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, ".gitmodules"), []byte(gm), 0o644))
				initNestedRepo(t, filepath.Join(wt.Dir, "pkg"), true)

				patch, err := wt.CapturePatch(ctx)
				require.Empty(t, patch)
				var embeddedErr *EmbeddedRepoError
				require.ErrorAs(t, err, &embeddedErr)
				assert.Equal(t, []string{"pkg"}, embeddedErr.Paths)
			})
		}
	})

	t.Run("weak gitmodules entries without url or superseded path are rejected", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			gm   string
		}{
			{
				name: "missing url",
				gm:   "[submodule \"pkg\"]\n\tpath = pkg\n",
			},
			{
				name: "superseded duplicate path",
				gm:   "[submodule \"pkg\"]\n\tpath = pkg\n\tpath = other\n\turl = https://example.com/pkg.git\n",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				repo := gittest.NewRepoWithCommit(t)
				wt := newTestWorktree(t, repo, Options{})

				require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, ".gitmodules"), []byte(tc.gm), 0o644))
				initNestedRepo(t, filepath.Join(wt.Dir, "pkg"), true)

				patch, err := wt.CapturePatch(ctx)
				require.Empty(t, patch)
				var embeddedErr *EmbeddedRepoError
				require.ErrorAs(t, err, &embeddedErr)
				assert.Equal(t, []string{"pkg"}, embeddedErr.Paths)
			})
		}
	})

	t.Run("gitignored gitmodules does not register gitlink", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		repo.CommitFile(".gitignore", ".gitmodules\n", "ignore gitmodules")
		wt := newTestWorktree(t, repo, Options{})

		gm := "[submodule \"pkg\"]\n\tpath = pkg\n\turl = https://example.com/pkg.git\n\tignore = all\n"
		require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, ".gitmodules"), []byte(gm), 0o644))
		initNestedRepo(t, filepath.Join(wt.Dir, "pkg"), true)

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"pkg"}, embeddedErr.Paths)
	})

	t.Run("malformed gitmodules error names candidate folder", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, ".gitmodules"), []byte("[broken\n"), 0o644))
		initNestedRepo(t, filepath.Join(wt.Dir, "pkg"), true)

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		require.ErrorContains(t, err, `"pkg"`)
		require.ErrorContains(t, err, ".gitmodules")
	})

	t.Run("untracked nested repo still detected when existing submodule index is corrupt", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		dep := gittest.NewRepoWithCommit(t)
		repo.Run("-c", "protocol.file.allow=always", "submodule", "add", "file://"+filepath.ToSlash(dep.Root), "libs/dep")
		repo.Run("commit", "-m", "add submodule")

		wt := newTestWorktree(t, repo, Options{InitSubmodules: true})
		subGitDir, err := gitcmd.New().Output(ctx, filepath.Join(wt.Dir, "libs", "dep"), "rev-parse", "--git-dir")
		require.NoError(t, err)
		resolvedSubGitDir := filepath.Clean(strings.TrimSpace(string(subGitDir)))
		if !filepath.IsAbs(resolvedSubGitDir) {
			resolvedSubGitDir = filepath.Join(wt.Dir, "libs", "dep", resolvedSubGitDir)
		}
		require.NoError(t, os.WriteFile(filepath.Join(resolvedSubGitDir, "index"), []byte("corrupt"), 0o644))

		initNestedRepo(t, filepath.Join(wt.Dir, "pkg"), true)

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"pkg"}, embeddedErr.Paths)
	})

	t.Run("tracked file replaced by nested repo", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		repo.CommitFile("pkg", "regular file\n", "add file pkg")
		wt := newTestWorktree(t, repo, Options{})

		require.NoError(t, os.Remove(filepath.Join(wt.Dir, "pkg")))
		initNestedRepo(t, filepath.Join(wt.Dir, "pkg"), true)

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"pkg"}, embeddedErr.Paths)
	})

	t.Run("overrides showUntrackedFiles and handles staged rename", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		repo.Config("status.showUntrackedFiles", "no")
		repo.Config("diff.ignoreSubmodules", "all")
		wt := newTestWorktree(t, repo, Options{})

		_, _, err := gitcmd.New().Run(ctx, wt.Dir, nil, "mv", "base.txt", "renamed.txt")
		require.NoError(t, err)
		initNestedRepo(t, filepath.Join(wt.Dir, "pkg"), true)
		staged, err := gitcmd.New().Output(ctx, wt.Dir, "write-tree")
		require.NoError(t, err)

		patch, err := wt.CapturePatch(ctx)
		require.Empty(t, patch)
		var embeddedErr *EmbeddedRepoError
		require.ErrorAs(t, err, &embeddedErr)
		assert.Equal(t, []string{"pkg"}, embeddedErr.Paths)
		after, err := gitcmd.New().Output(ctx, wt.Dir, "write-tree")
		require.NoError(t, err)
		assert.Equal(t, string(staged), string(after), "a rejected capture must not stage anything")
	})
}

func TestCapturePatchReadsGitmodulesUnderRelativeParentDir(t *testing.T) {
	repo := gittest.NewRepoWithCommit(t)
	t.Chdir(repo.Root)
	require.NoError(t, os.Mkdir("worktrees", 0o755))
	wt := newTestWorktree(t, repo, Options{ParentDir: "worktrees"})
	gm := "[submodule \"dep\"]\n\tpath = dep\n\turl = https://example.com/dep.git\n"
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, ".gitmodules"), []byte(gm), 0o644))
	nested := initNestedRepo(t, filepath.Join(wt.Dir, "dep"), true)
	nested.Run("update-ref", "refs/remotes/origin/main", "HEAD") // The remote has the commit.

	patch, err := wt.CapturePatch(t.Context())
	require.NoError(t, err)
	assert.Contains(t, patch, "Subproject commit")

	_, _, err = gitcmd.New().Run(t.Context(), wt.Dir, nil, "reset", "-q")
	require.NoError(t, err)
	nested.WriteFile("draft.txt", "draft\n")
	_, err = wt.CapturePatch(t.Context())
	require.ErrorContains(t, err, "uncommitted changes in submodule", "the patch cannot hold draft.txt")
}

func TestCapturePatchAllowsNormalFilesSymlinksAndValidSubmodules(t *testing.T) {
	t.Parallel()

	t.Run("plain untracked directory and staged rename", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		_, _, err := gitcmd.New().Run(ctx, wt.Dir, nil, "mv", "base.txt", "renamed.txt")
		require.NoError(t, err)
		nestedFile := filepath.Join(wt.Dir, "pkg", "sub", "hello.txt")
		require.NoError(t, os.MkdirAll(filepath.Dir(nestedFile), 0o755))
		require.NoError(t, os.WriteFile(nestedFile, []byte("hello\n"), 0o644))

		patch, err := wt.CapturePatch(ctx)
		require.NoError(t, err)
		require.NoError(t, ApplyPatch(ctx, repo.Root, patch))

		got, err := os.ReadFile(filepath.Join(repo.Root, "pkg", "sub", "hello.txt"))
		require.NoError(t, err)
		assert.Equal(t, "hello\n", string(got))
		assert.FileExists(t, filepath.Join(repo.Root, "renamed.txt"))
	})

	t.Run("symlink to external git repository", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		if runtime.GOOS == "windows" {
			t.Skip("creating symlinks on Windows requires elevated privileges")
		}
		repo := gittest.NewRepoWithCommit(t)
		external := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		require.NoError(t, os.Symlink(external.Root, filepath.Join(wt.Dir, "repo-link")))

		patch, err := wt.CapturePatch(ctx)
		require.NoError(t, err)
		require.NoError(t, ApplyPatch(ctx, repo.Root, patch))

		target, err := os.Readlink(filepath.Join(repo.Root, "repo-link"))
		require.NoError(t, err)
		assert.Equal(t, external.Root, target)
	})

	t.Run("gitignored nested repository", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		repo.CommitFile(".gitignore", "scratch/\n", "ignore scratch")
		wt := newTestWorktree(t, repo, Options{})

		initNestedRepo(t, filepath.Join(wt.Dir, "scratch", "pkg"), true)
		require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "base.txt"), []byte("kept\n"), 0o644))

		patch, err := wt.CapturePatch(ctx)
		require.NoError(t, err)
		assert.NotContains(t, patch, "scratch/pkg")
		require.NoError(t, ApplyPatch(ctx, repo.Root, patch))

		got, err := os.ReadFile(filepath.Join(repo.Root, "base.txt"))
		require.NoError(t, err)
		assert.Equal(t, "kept\n", string(got))
	})

	t.Run("existing submodule updated to new commit", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		dep := gittest.NewRepoWithCommit(t)
		repo.Run("-c", "protocol.file.allow=always", "submodule", "add", "file://"+filepath.ToSlash(dep.Root), "libs/dep")
		repo.Run("commit", "-m", "add submodule")

		wt := newTestWorktree(t, repo, Options{InitSubmodules: true})
		subDir := filepath.Join(wt.Dir, "libs", "dep")
		require.NoError(t, os.WriteFile(filepath.Join(subDir, "extra.txt"), []byte("v2\n"), 0o644))
		runner := gitcmd.New()
		_, _, err := runner.Run(ctx, subDir, nil, "add", "extra.txt")
		require.NoError(t, err)
		_, _, err = runner.Run(ctx, subDir, nil, "-c", "user.name="+gittest.UserName, "-c", "user.email="+gittest.UserEmail, "commit", "-m", "advance submodule")
		require.NoError(t, err)

		_, err = wt.CapturePatch(ctx)
		require.ErrorContains(t, err, `new commit of submodule "libs/dep"`, "the commit exists only in this worktree")
		_, _, err = runner.Run(ctx, subDir, nil, "push", "origin", "HEAD:refs/heads/advanced")
		require.NoError(t, err)
		patch, err := wt.CapturePatch(ctx)
		require.NoError(t, err)
		assert.Contains(t, patch, "Subproject commit")

		_, _, err = runner.Run(ctx, wt.Dir, nil, "submodule", "deinit", "--force", "libs/dep")
		require.NoError(t, err)
		_, err = wt.CapturePatch(ctx)
		require.ErrorContains(t, err, `new commit of submodule "libs/dep"`, "the commit can no longer be checked")
	})

	t.Run("submodule commit hidden by its ignore setting", func(t *testing.T) {
		t.Parallel()
		repo := gittest.NewRepoWithCommit(t)
		dep := gittest.NewRepoWithCommit(t)
		repo.Run("-c", "protocol.file.allow=always", "submodule", "add", "file://"+filepath.ToSlash(dep.Root), "dep")
		repo.Run("config", "-f", ".gitmodules", "submodule.dep.ignore", "all")
		repo.Run("commit", "-am", "add submodule")
		wt := newTestWorktree(t, repo, Options{InitSubmodules: true})
		_, err := wt.CapturePatch(t.Context())
		require.NoError(t, err)

		repo.Run("-C", filepath.Join(wt.Dir, "dep"), "-c", "user.name="+gittest.UserName, "-c", "user.email="+gittest.UserEmail,
			"commit", "--allow-empty", "-m", "advance submodule")
		// Git versions differ in whether git add stages such a commit. If it does,
		// the commit is rejected because no remote has it.
		want := `new commit of submodule "dep" is not staged`
		if repo.Run("-C", wt.Dir, "add", "--dry-run", "-A") != "" {
			want = `new commit of submodule "dep" was not found on a branch of its remote`
		}
		_, err = wt.CapturePatch(t.Context())
		require.ErrorContains(t, err, want)

		// git add leaves a conflict in an ignored submodule unresolved.
		head := repo.Run("-C", filepath.Join(wt.Dir, "dep"), "rev-parse", "HEAD")
		index := fmt.Sprintf("0 %040d\tdep\n160000 %s 1\tdep\n160000 %s 2\tdep\n160000 %s 3\tdep\n", 0, dep.Head(), dep.Head(), head)
		_, _, err = gitcmd.New().Run(t.Context(), wt.Dir, strings.NewReader(index), "update-index", "--index-info")
		require.NoError(t, err)
		_, err = wt.CapturePatch(t.Context())
		require.ErrorContains(t, err, want)
	})

	t.Run("moved submodule that is not initialized", func(t *testing.T) {
		t.Parallel()
		repo := gittest.NewRepoWithCommit(t)
		dep := gittest.NewRepoWithCommit(t)
		repo.Run("-c", "protocol.file.allow=always", "submodule", "add", "file://"+filepath.ToSlash(dep.Root), "dep")
		dep.CommitFile("next.txt", "next\n", "next")
		repo.Run("-c", "protocol.file.allow=always", "submodule", "add", "file://"+filepath.ToSlash(dep.Root), "other")
		repo.Run("commit", "-m", "add submodules")
		wt := newTestWorktree(t, repo, Options{})
		repo.Run("-C", wt.Dir, "mv", "dep", "moved")
		if runtime.GOOS != "windows" {
			require.NoError(t, os.Symlink("moved", filepath.Join(wt.Dir, "dep")))
		}

		patch, err := wt.CapturePatch(t.Context())
		require.NoError(t, err)
		assert.Contains(t, patch, "moved")

		repo.Run("-C", wt.Dir, "rm", "other")
		repo.Run("-C", wt.Dir, "mv", "moved", "other")
		_, err = wt.CapturePatch(t.Context())
		require.NoError(t, err, "it replaced another submodule")
	})

	t.Run("existing gitlink without gitmodules", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		dep := gittest.NewRepoWithCommit(t)
		repo.Run("update-index", "--add", "--cacheinfo", "160000,"+dep.Head()+",dep")
		repo.Run("commit", "-m", "add bare gitlink")

		wt := newTestWorktree(t, repo, Options{})
		require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "base.txt"), []byte("changed\n"), 0o644))

		patch, err := wt.CapturePatch(ctx)
		require.NoError(t, err)
		require.NoError(t, ApplyPatch(ctx, repo.Root, patch))
		got, err := os.ReadFile(filepath.Join(repo.Root, "base.txt"))
		require.NoError(t, err)
		assert.Equal(t, "changed\n", string(got))
	})

	t.Run("new submodule added via git submodule add", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		dep := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		runner := gitcmd.New().WithConfig("protocol.file.allow", "always")
		_, _, err := runner.Run(ctx, wt.Dir, nil, "submodule", "add", "file://"+filepath.ToSlash(dep.Root), "libs/dep")
		require.NoError(t, err)

		patch, err := wt.CapturePatch(ctx)
		require.NoError(t, err)
		assert.Contains(t, patch, ".gitmodules")
		assert.Contains(t, patch, "Subproject commit")
	})

	t.Run("untracked nested repo registered in gitmodules with exact path and ignore=all", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			clearBaseSH bool
		}{
			{name: "with BaseSHA"},
			{name: "cached fallback", clearBaseSH: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ctx := t.Context()
				repo := gittest.NewRepoWithCommit(t)
				wt := newTestWorktree(t, repo, Options{})
				if tc.clearBaseSH {
					wt.BaseSHA = ""
				}

				gm := "[submodule \"custom\"]\n\tpath = libs/dep\n\turl = https://example.com/dep.git\n\tignore = all\n"
				require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, ".gitmodules"), []byte(gm), 0o644))
				initNestedRepo(t, filepath.Join(wt.Dir, "libs", "dep"), true).
					Run("update-ref", "refs/remotes/origin/main", "HEAD") // The remote has the commit.

				patch, err := wt.CapturePatch(ctx)
				require.NoError(t, err)
				assert.Contains(t, patch, ".gitmodules")
				assert.Contains(t, patch, "Subproject commit")
			})
		}
	})

	t.Run("git init inside already tracked folder still captures new files", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		repo.CommitFile("tracked/existing.txt", "existing\n", "add tracked folder")
		wt := newTestWorktree(t, repo, Options{})

		trackedDir := filepath.Join(wt.Dir, "tracked")
		initNestedRepo(t, trackedDir, true)
		require.NoError(t, os.WriteFile(filepath.Join(trackedDir, "added.txt"), []byte("added\n"), 0o644))

		patch, err := wt.CapturePatch(ctx)
		require.NoError(t, err)
		require.NoError(t, ApplyPatch(ctx, repo.Root, patch))

		got, err := os.ReadFile(filepath.Join(repo.Root, "tracked", "added.txt"))
		require.NoError(t, err)
		assert.Equal(t, "added\n", string(got))
	})

	t.Run("clean worktree and reverted commit return empty patch", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		repo := gittest.NewRepoWithCommit(t)
		wt := newTestWorktree(t, repo, Options{})

		patch, err := wt.CapturePatch(ctx)
		require.NoError(t, err)
		assert.Empty(t, patch)

		require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "base.txt"), []byte("temp\n"), 0o644))
		runner := gitcmd.New()
		_, _, err = runner.Run(ctx, wt.Dir, nil, "add", "base.txt")
		require.NoError(t, err)
		_, _, err = runner.Run(ctx, wt.Dir, nil, "-c", "user.name="+gittest.UserName, "-c", "user.email="+gittest.UserEmail, "commit", "-m", "temp")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "base.txt"), []byte("base\n"), 0o644))

		patch, err = wt.CapturePatch(ctx)
		require.NoError(t, err)
		assert.Empty(t, patch)

		wt.BaseSHA = strings.Repeat("1", 40)
		_, err = wt.CapturePatch(ctx)
		require.Error(t, err, "a missing base must not fall back to the agent's own commit")
	})
}

func TestCreateSkipsHooksFromConfig(t *testing.T) {
	t.Parallel()
	repo := gittest.NewRepoWithCommit(t)
	marker := filepath.Join(t.TempDir(), "ran")
	repo.Config("hook.mark.x.command", "touch '"+filepath.ToSlash(marker)+"'")
	repo.Config("hook.mark.x.event", "post-checkout")
	repo.Run("checkout", "-b", "other")
	if os.Remove(marker) != nil {
		t.Skip("this Git does not run hooks from its configuration")
	}
	repo.Run("-c", "hook.post-checkout.enabled=false", "checkout", "-b", "third")
	if os.Remove(marker) != nil { // Git 2.54 cannot turn off all hooks of an event.
		included := filepath.Join(t.TempDir(), "config")
		repo.Config("includeIf.gitdir:**/worktrees/**.path", filepath.ToSlash(included))
		for _, event := range []string{"post-checkout", "post-index-change", "reference-transaction"} {
			repo.Run("config", "-f", included, "--add", "hook.inner.event", event)
		}
		repo.Run("config", "-f", included, "hook.inner.command", "touch '"+filepath.ToSlash(marker)+"'")
	}
	dep := gittest.NewRepoWithCommit(t)
	repo.Run("-c", "protocol.file.allow=always", "submodule", "add", "file://"+filepath.ToSlash(dep.Root), "dep")
	repo.Run("commit", "-m", "add submodule")
	_ = os.Remove(marker)
	runner := gitcmd.New().WithConfig("hook.all.event", "post-checkout").
		WithConfig("hook.all.command", "touch '"+filepath.ToSlash(marker)+"'")
	newTestWorktree(t, repo, Options{InitSubmodules: true, Runner: runner})
	assert.NoFileExists(t, marker)
}

func TestCapturePatchLeavesOutGloballyIgnoredFiles(t *testing.T) {
	home := hometest.Isolate(t)
	require.NoError(t, os.WriteFile(filepath.Join(home, "ignore"), []byte("local-secrets.env\n"), 0o600))
	config := filepath.Join(home, "config")
	require.NoError(t, os.WriteFile(config, []byte("[core]\n\texcludesFile = ~/ignore\n"), 0o600))
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	repo := gittest.NewRepoWithCommit(t)
	repo.Run("config", "--unset-all", "core.excludesFile") // The fixture hides the user's file.
	wt := newTestWorktree(t, repo, Options{})
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "local-secrets.env"), []byte("secret\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "new.txt"), []byte("new\n"), 0o600))
	patch, err := wt.CapturePatch(t.Context())
	require.NoError(t, err)
	assert.Contains(t, patch, "new.txt")
	assert.NotContains(t, patch, "secret")
}

func TestCapturePatchExcludesUntrackedAppleDoubleFiles(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := gittest.NewRepoWithCommit(t)
	repo.CommitFile("._tracked", "v1\n", "add tracked dot-underscore file")
	appleDoublePayload := append([]byte{0x00, 0x05, 0x16, 0x07}, []byte("appledouble-meta")...)

	wt := newTestWorktree(t, repo, Options{})
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "._f"), appleDoublePayload, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "._.git"), appleDoublePayload, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "._[x] meta.txt"), appleDoublePayload, 0o644))
	require.NoError(t, os.MkdirAll(filepath.Join(wt.Dir, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "sub", "._nested"), appleDoublePayload, 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "sub", "real.txt"), []byte("hello\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "._tracked"), []byte("v2\n"), 0o644))
	// Renaming an ordinary file to a ._* name must NOT be dropped as AppleDouble.
	require.NoError(t, os.Rename(filepath.Join(wt.Dir, "base.txt"), filepath.Join(wt.Dir, "._base.txt")))

	patch, err := wt.CapturePatch(ctx)
	require.NoError(t, err)
	assert.Contains(t, patch, "sub/real.txt")
	assert.Contains(t, patch, "._tracked")
	assert.Contains(t, patch, "._base.txt")
	assert.NotContains(t, patch, "._f")
	assert.NotContains(t, patch, "._.git")
	assert.NotContains(t, patch, "._[x] meta.txt")
	assert.NotContains(t, patch, "._nested")

	// Applying succeeds even when the target tree also holds AppleDouble files.
	require.NoError(t, os.WriteFile(filepath.Join(repo.Root, "._f"), appleDoublePayload, 0o644))
	require.NoError(t, ApplyPatch(ctx, repo.Root, patch))
	got, err := os.ReadFile(filepath.Join(repo.Root, "sub", "real.txt"))
	require.NoError(t, err)
	assert.Equal(t, "hello\n", string(got))
	gotTracked, err := os.ReadFile(filepath.Join(repo.Root, "._tracked"))
	require.NoError(t, err)
	assert.Equal(t, "v2\n", string(gotTracked))
	gotRenamed, err := os.ReadFile(filepath.Join(repo.Root, "._base.txt"))
	require.NoError(t, err)
	assert.Equal(t, "base\n", string(gotRenamed))
}

func TestCheckPatchExistingFileReturnsPatchConflictError(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	repo := gittest.NewRepoWithCommit(t)
	wt := newTestWorktree(t, repo, Options{})
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "added.txt"), []byte("from patch\n"), 0o644))

	patch, err := wt.CapturePatch(ctx)
	require.NoError(t, err)

	// Target checkout already has the same new file.
	require.NoError(t, os.WriteFile(filepath.Join(repo.Root, "added.txt"), []byte("already here\n"), 0o644))
	err = CheckPatch(ctx, repo.Root, patch)
	var conflictErr *PatchConflictError
	require.ErrorAs(t, err, &conflictErr)
	assert.Contains(t, conflictErr.Detail, "already exists")
}

func TestCreateWithRelativeParentDir(t *testing.T) {
	ctx := t.Context()
	repo := gittest.NewRepoWithCommit(t)
	cwdDir := t.TempDir()
	relParent := "worktrees"
	require.NoError(t, os.MkdirAll(filepath.Join(cwdDir, relParent), 0o755))
	t.Chdir(cwdDir)

	wt, err := Create(ctx, repo.Root, "HEAD", Options{ParentDir: relParent})
	require.NoError(t, err)
	t.Cleanup(func() {
		// Cleanup runs after t.Context() is canceled.
		_ = wt.Close(context.WithoutCancel(ctx))
	})

	assert.True(t, filepath.IsAbs(wt.Dir))
	expectedParent, err := filepath.EvalSymlinks(filepath.Join(cwdDir, relParent))
	require.NoError(t, err)
	actualParent, err := filepath.EvalSymlinks(filepath.Dir(wt.Dir))
	require.NoError(t, err)
	assert.Equal(t, expectedParent, actualParent)
	assert.FileExists(t, filepath.Join(wt.Dir, "base.txt"))

	if runtime.GOOS != "windows" {
		realParent := filepath.Join(cwdDir, "real-parent")
		realSub := filepath.Join(realParent, "sub")
		require.NoError(t, os.MkdirAll(realSub, 0o755))
		require.NoError(t, os.Symlink(realSub, filepath.Join(cwdDir, "link")))

		linkParent := "link" + string(filepath.Separator) + ".."
		wtLink, err := Create(ctx, repo.Root, "HEAD", Options{ParentDir: linkParent})
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = wtLink.Close(context.WithoutCancel(ctx))
		})
		wantReal, err := filepath.EvalSymlinks(realParent)
		require.NoError(t, err)
		gotReal, err := filepath.EvalSymlinks(filepath.Dir(wtLink.Dir))
		require.NoError(t, err)
		assert.Equal(t, wantReal, gotReal)
		assert.FileExists(t, filepath.Join(wtLink.Dir, "base.txt"))
	}
}

func TestListSubmodulePathsFromSubfolder(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dep := gittest.NewRepoWithCommit(t)
	repo := gittest.NewRepoWithCommit(t)
	repo.CommitFile("sub/dir/note.txt", "note\n", "add subfolder")
	repo.Run("-c", "protocol.file.allow=always", "submodule", "add", "file://"+filepath.ToSlash(dep.Root), "lib/dep")
	repo.Run("commit", "-m", "add submodule")

	paths, err := ListSubmodulePaths(ctx, gitcmd.New(), filepath.Join(repo.Root, "sub", "dir"))
	require.NoError(t, err)
	assert.Equal(t, []string{"lib/dep"}, paths)
}

func TestApplyPatchPreCanceledLeavesWorkingTreeUntouched(t *testing.T) {
	t.Parallel()
	repo := gittest.NewRepoWithCommit(t)
	wt := newTestWorktree(t, repo, Options{})
	require.NoError(t, os.WriteFile(filepath.Join(wt.Dir, "new.txt"), []byte("hello\n"), 0o644))
	patch, err := wt.CapturePatch(t.Context())
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err = ApplyPatch(ctx, repo.Root, patch)
	require.ErrorIs(t, err, context.Canceled)
	assert.NoFileExists(t, filepath.Join(repo.Root, "new.txt"))
}
