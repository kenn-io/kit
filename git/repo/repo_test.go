package gitrepo

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitenv "go.kenn.io/kit/git/env"
	gittest "go.kenn.io/kit/git/test"
)

func TestIsUnbornHead(t *testing.T) {
	repo := gittest.NewRepo(t, gittest.Options{ConfigureUser: true})
	if !IsUnbornHead(t.Context(), repo.Root) {
		require.FailNow(t, "newly initialized repo should have unborn HEAD")
	}

	repo.CommitFile("a.txt", "a\n", "initial")
	if IsUnbornHead(t.Context(), repo.Root) {
		require.FailNow(t, "repo with a commit should not have unborn HEAD")
	}
}

func TestIsAncestorDistinguishesNegativeFromGitErrors(t *testing.T) {
	repo := gittest.NewRepoWithCommit(t)
	base := repo.Head()
	repo.CommitFile("b.txt", "b\n", "second")
	head := repo.Head()

	ok, err := IsAncestor(t.Context(), repo.Root, base, head)
	if err != nil || !ok {
		require.FailNow(t, fmt.Sprintf("base should be ancestor of head: ok=%v err=%v", ok, err))
	}

	ok, err = IsAncestor(t.Context(), repo.Root, head, base)
	if err != nil {
		require.FailNow(t, fmt.Sprintf("non-ancestor should not be an error: %v", err))
	}
	if ok {
		require.FailNow(t, "head should not be ancestor of base")
	}
}

func TestWorktreePathForBranchSkipsStalePaths(t *testing.T) {
	require := require.New(t)
	repo := gittest.NewRepoWithCommit(t)
	wt := repo.AddWorktree("feature")

	path, ok, err := WorktreePathForBranch(t.Context(), repo.Root, "feature")
	if err != nil || !ok || path != wt {
		require.FailNow(fmt.Sprintf("path=%q ok=%v err=%v, want %q true nil", path, ok, err, wt))
	}

	if err := os.RemoveAll(wt); err != nil {
		require.FailNow(err.Error())
	}
	path, ok, err = WorktreePathForBranch(t.Context(), repo.Root, "feature")
	if err != nil {
		require.FailNow(err.Error())
	}
	if ok || path != repo.Root {
		require.FailNow(fmt.Sprintf("stale worktree should fall back to repo root false, got %q %v", path, ok))
	}

	require.NoError(os.Mkdir(wt, 0o755))
	path, ok, err = WorktreePathForBranch(t.Context(), repo.Root, "feature")
	require.NoError(err)
	require.False(ok, "a recreated folder is not the worktree")
	require.Equal(repo.Root, path)
}

func TestWorktreePathForBranchReportsRebaseAndBisect(t *testing.T) {
	t.Parallel()
	repo := gittest.NewRepoWithCommit(t)
	feature := gittest.Repo{T: t, Root: repo.AddWorktree("feature"), Runner: repo.Runner}
	feature.CommitFile("base.txt", "one\n", "one")
	feature.CommitFile("base.txt", "two\n", "two")
	repo.CommitFile("base.txt", "main\n", "main")

	_, _, err := feature.RunRaw("rebase", "main")
	require.Error(t, err, "the rebase must stop at a conflict")
	_, _, err = WorktreePathForBranch(t.Context(), repo.Root, "feature")
	require.ErrorContains(t, err, "feature is being rebased or bisected in "+feature.Root)
	feature.Run("rebase", "--abort")

	feature.Run("bisect", "start", "HEAD", "HEAD~2")
	_, _, err = WorktreePathForBranch(t.Context(), repo.Root, "feature")
	require.ErrorContains(t, err, "feature is being rebased or bisected in "+feature.Root)

	// Git finds the enclosing checkout from a recreated worktree folder.
	stale := filepath.Join(repo.Root, "stale")
	repo.Run("worktree", "add", "--detach", stale)
	require.NoError(t, os.RemoveAll(stale))
	require.NoError(t, os.Mkdir(stale, 0o755))
	repo.Run("worktree", "lock", stale) // Otherwise Git calls it prunable.
	repo.Run("bisect", "start")
	repo.Checkout("-b", "other")
	_, ok, err := WorktreePathForBranch(t.Context(), repo.Root, "main")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestResolveRejectsPathNames(t *testing.T) {
	t.Parallel()
	repo := gittest.NewRepoWithCommit(t)

	got, err := Resolve(t.Context(), repo.Root, "main")
	require.NoError(t, err)
	require.Equal(t, repo.Head(), got)
	_, err = Resolve(t.Context(), repo.Root, "base.txt")
	require.Error(t, err)
}

func TestHasUncommittedChangesSeesHiddenUntrackedFiles(t *testing.T) {
	t.Parallel()
	repo := gittest.NewRepoWithCommit(t)
	repo.Config("status.showUntrackedFiles", "no")
	repo.WriteFile("new.txt", "new\n")

	dirty, err := HasUncommittedChanges(t.Context(), repo.Root)

	require.NoError(t, err)
	require.True(t, dirty)
}

func TestMainRootThroughSymlinkedCheckoutSubdir(t *testing.T) {
	repo := gittest.NewRepoWithCommit(t)
	require.NoError(t, os.Mkdir(filepath.Join(repo.Root, "pkg"), 0o755))
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(repo.Root, link); err != nil {
		t.Skipf("cannot create directory symlink: %v", err)
	}

	want, err := Root(t.Context(), repo.Root)
	require.NoError(t, err)
	t.Chdir(link)
	paths := []string{filepath.Join(link, "pkg"), ".", "", "pkg"}
	// Windows resolves ".." before following the link, outside the checkout.
	if runtime.GOOS != "windows" {
		pkgLink := filepath.Join(t.TempDir(), "pkg-link")
		require.NoError(t, os.Symlink(filepath.Join(repo.Root, "pkg"), pkgLink))
		paths = append(paths, pkgLink+"/..")
	}
	for _, path := range paths {
		got, err := MainRoot(t.Context(), path)
		require.NoError(t, err, "path %q", path)
		assert.Equal(t, want, got, "path %q", path)
	}
}

func TestMainRootReturnsCheckoutRootForBareBackedWorktree(t *testing.T) {
	ctx := t.Context()
	bareRepo := gittest.NewBareRepo(t)
	seedRepo := gittest.NewRepoWithCommit(t)
	seedRepo.Run("remote", "add", "origin", bareRepo.Root)
	seedRepo.Run("push", "origin", "HEAD:main")

	worktreeDir := filepath.Join(t.TempDir(), "worktree")
	bareRepo.Run("worktree", "add", worktreeDir, "main")
	t.Cleanup(func() {
		_, _, _ = bareRepo.Runner.Run(ctx, bareRepo.Root, nil, "worktree", "remove", "--force", worktreeDir)
	})

	got, err := MainRoot(ctx, worktreeDir)
	if err != nil {
		require.FailNow(t, err.Error())
	}
	want, err := Root(ctx, worktreeDir)
	if err != nil {
		require.FailNow(t, err.Error())
	}
	if got != want {
		require.FailNow(t, fmt.Sprintf("MainRoot() = %q, want checkout root %q", got, want))
	}
}

func TestLooksLikeSHAUsesLengthAndHexPattern(t *testing.T) {
	for _, value := range []string{"abcdef0", "ABCDEF0123456789"} {
		if !LooksLikeSHA(value) {
			require.FailNow(t, fmt.Sprintf("%q should look like a SHA", value))
		}
	}
	for _, value := range []string{"dead", "not-a-sha", "abcdefg"} {
		if LooksLikeSHA(value) {
			require.FailNow(t, fmt.Sprintf("%q should not look like a SHA", value))
		}
	}
}

func TestHooksPathAndEnsureAbsoluteHooksPath(t *testing.T) {
	gitDirHooks := filepath.Join(".git", "custom-hooks")
	outsideHooks := filepath.Join("..", "shared-hooks")
	mainCopy := func(rel string) func(main, _ string) string {
		return func(main, _ string) string { return filepath.Join(main, rel) }
	}
	ownCopy := func(rel string) func(_, wt string) string {
		return func(_, wt string) string { return filepath.Join(wt, rel) }
	}
	for _, tc := range []struct {
		name string
		raw  string
		// track commits a hook under this directory before the worktree
		// is created.
		track string
		// anchored reports whether the value becomes absolute under the
		// main checkout.
		anchored  bool
		wantHooks func(main, wt string) string
	}{
		{
			name:      "untracked working tree dir uses main checkout",
			raw:       ".githooks",
			anchored:  true,
			wantHooks: mainCopy(".githooks"),
		},
		{
			name:      "git dir path uses main checkout",
			raw:       gitDirHooks,
			anchored:  true,
			wantHooks: mainCopy(gitDirHooks),
		},
		{
			name:      "outside path uses main checkout",
			raw:       outsideHooks,
			anchored:  true,
			wantHooks: mainCopy(outsideHooks),
		},
		{
			name:      "tracked dir stays per worktree",
			raw:       ".githooks",
			track:     ".githooks",
			wantHooks: ownCopy(".githooks"),
		},
		{
			name:      "unclean tracked dir stays per worktree",
			raw:       "./tools/../.githooks",
			track:     ".githooks",
			wantHooks: ownCopy(".githooks"),
		},
		{
			name:      "husky tracked parent dir stays per worktree",
			raw:       ".husky/_",
			track:     ".husky",
			wantHooks: ownCopy(".husky/_"),
		},
		{
			name:      "husky untracked parent dir uses main checkout",
			raw:       ".husky/_",
			anchored:  true,
			wantHooks: mainCopy(".husky/_"),
		},
		{
			name:      "root underscore without parent dir uses main checkout",
			raw:       "_",
			anchored:  true,
			wantHooks: mainCopy("_"),
		},
		{
			name: "tilde path is left for git",
			raw:  "~/hooks",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			ctx := t.Context()
			// Resolve symlinks (macOS /var -> /private/var) so paths
			// from Git and from the fixture compare equal.
			repo := gittest.NewRepo(t, gittest.Options{ConfigureUser: true, ResolvePath: true})
			repo.CommitFile(filepath.Join("sub", "a.txt"), "a\n", "initial")
			if tc.track != "" {
				repo.CommitFile(filepath.Join(tc.track, "pre-commit"), "#!/bin/sh\n", "add hooks")
			}
			main := repo.Root
			wt := repo.AddWorktree("feature")
			repo.Config("core.hooksPath", tc.raw)

			if tc.wantHooks != nil {
				got, err := HooksPath(ctx, wt)
				require.NoError(err)
				assert.Equal(t, tc.wantHooks(main, wt), got, "before normalization")
				got, err = HooksPath(ctx, filepath.Join(wt, "sub"))
				require.NoError(err)
				assert.Equal(t, tc.wantHooks(main, wt), got, "nested dir before normalization")
			}

			require.NoError(EnsureAbsoluteHooksPath(ctx, wt))
			want := tc.raw
			if tc.anchored {
				want = filepath.Join(main, tc.raw)
			}
			assert.Equal(t, want, repo.Run("config", "--local", "core.hooksPath"))

			if tc.wantHooks != nil {
				got, err := HooksPath(ctx, wt)
				require.NoError(err)
				assert.Equal(t, tc.wantHooks(main, wt), got, "linked worktree")
				got, err = HooksPath(ctx, filepath.Join(wt, "sub"))
				require.NoError(err)
				assert.Equal(t, tc.wantHooks(main, wt), got, "linked worktree nested dir")
				got, err = HooksPath(ctx, main)
				require.NoError(err)
				assert.Equal(t, tc.wantHooks(main, main), got, "main checkout")
			}
		})
	}
}

func TestHooksPathDefaultsToCommonGitDir(t *testing.T) {
	repo := gittest.NewRepoWithCommit(t)
	main, err := filepath.EvalSymlinks(repo.Root)
	require.NoError(t, err)
	wt := repo.AddWorktree("feature")

	got, err := HooksPath(t.Context(), wt)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(main, ".git", "hooks"), got)
}

func TestHooksPathInBareRepository(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	project := filepath.Join(root, "project")
	bare := filepath.Join(project, ".git")
	git(t, root, "init", "-q", "--bare", bare)

	for _, hooks := range []string{"hooks", "custom-hooks"} {
		if hooks != "hooks" {
			git(t, bare, "config", "core.hooksPath", hooks)
		}
		for _, path := range []string{project, bare, filepath.Join(bare, "info")} {
			got, err := HooksPath(t.Context(), path)
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(bare, hooks), got, "from %s", path)
		}
	}
}

func TestSubmoduleWorktreeLocations(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	src := filepath.Join(root, "src")
	git(t, root, "init", "-q", src)
	commitFile(t, src, "pkg/a.txt")
	super := filepath.Join(root, "super")
	git(t, root, "init", "-q", super)
	git(t, super, "submodule", "add", "-q", src, "lib")
	lib := filepath.Join(super, "lib")
	linked := filepath.Join(root, "linked")
	git(t, lib, "worktree", "add", "-q", "-b", "feature", linked)

	// Sparse checkout moves core.worktree to another config file.
	for _, sparse := range []bool{false, true} {
		if sparse {
			git(t, lib, "sparse-checkout", "set", "pkg")
		}
		for _, path := range []string{lib, linked} {
			got, ok, err := WorktreePathForBranch(ctx, path, "main")
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, lib, got, "from %s, sparse %v", path, sparse)
		}
		got, err := MainRoot(ctx, linked)
		require.NoError(t, err)
		assert.Equal(t, lib, got, "sparse %v", sparse)
	}
}

func TestWorktreePathForBranchWithSeparateGitDir(t *testing.T) {
	t.Parallel()
	for _, store := range []string{"store.git", "data/.git"} {
		t.Run(store, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			require.NoError(t, os.Mkdir(filepath.Join(root, "data"), 0o755))
			checkout := filepath.Join(root, "checkout")
			git(t, root, "init", "-q", "--separate-git-dir", filepath.Join(root, filepath.FromSlash(store)), checkout)
			commitFile(t, checkout, "pkg/a.txt")
			linked := filepath.Join(root, "linked")
			git(t, checkout, "worktree", "add", "-q", "-b", "feature", linked)

			got, ok, err := WorktreePathForBranch(ctx, filepath.Join(checkout, "pkg"), "main")
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, checkout, got)

			if store == "store.git" {
				// Git keeps no way back from the store to the checkout.
				_, _, err = WorktreePathForBranch(ctx, linked, "main")
				require.Error(t, err)
			}

			git(t, checkout, "config", "core.worktree", checkout)
			got, ok, err = WorktreePathForBranch(ctx, linked, "main")
			require.NoError(t, err)
			assert.True(t, ok)
			assert.Equal(t, checkout, got)
			got, err = MainRoot(ctx, linked)
			require.NoError(t, err)
			assert.Equal(t, checkout, got)
		})
	}
}

// Git checks who owns a repository unless the user trusts the checkout. That
// trust does not cover commands that run inside the Git directory.
func TestLocationsInRepositoryOfAnotherOwner(t *testing.T) {
	ctx := t.Context()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	src, super := filepath.Join(root, "src"), filepath.Join(root, "super")
	if runtime.GOOS != "windows" {
		src += " " // a name can end in a space, except on Windows
	}
	lib, linked := filepath.Join(super, "lib"), filepath.Join(root, "linked")
	git(t, root, "init", "-q", src)
	commitFile(t, src, "pkg/a.txt")
	git(t, src, "worktree", "add", "-q", "-b", "feature", linked)
	git(t, src, "config", "core.hooksPath", "hooks")
	git(t, root, "init", "-q", super)
	git(t, super, "submodule", "add", "-q", src, "lib")

	config := filepath.Join(root, "gitconfig")
	for _, dir := range []string{src, linked, super, lib} {
		git(t, root, "config", "--file", config, "--add", "safe.directory", filepath.ToSlash(dir))
	}
	original := runner
	t.Cleanup(func() { runner = original })
	runner = runner.WithEnv(append(gitenv.StripAll(os.Environ()),
		"GIT_CONFIG_GLOBAL="+config, "GIT_CONFIG_NOSYSTEM=1", "GIT_TEST_ASSUME_DIFFERENT_OWNER=1"))
	runner.StripEnv = false
	_, err = Root(ctx, filepath.Join(src, ".git"))
	require.ErrorContains(t, err, "dubious ownership")

	got, err := MainRoot(ctx, linked)
	require.NoError(t, err)
	assert.Equal(t, src, got)
	got, err = HooksPath(ctx, linked)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(src, "hooks"), got)
	require.NoError(t, EnsureAbsoluteHooksPath(ctx, linked))
	for path, want := range map[string]string{linked: src, lib: lib} {
		got, ok, err := WorktreePathForBranch(ctx, path, "main")
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Equal(t, want, got)
	}
}

func TestMainRootOfSparseWorktreeOfBareClone(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"project.git", "project/.git"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			src := filepath.Join(root, "src")
			git(t, root, "init", "-q", src)
			commitFile(t, src, "pkg/a.txt")
			bare := filepath.Join(root, filepath.FromSlash(name))
			git(t, root, "clone", "-q", "--bare", src, bare)
			sparse, other := filepath.Join(root, "sparse"), filepath.Join(root, "other")
			git(t, bare, "worktree", "add", "-q", "-b", "sparse", sparse)
			git(t, bare, "worktree", "add", "-q", "-b", "other", other)
			git(t, sparse, "sparse-checkout", "set", "pkg")

			got, err := MainRoot(t.Context(), other)
			require.NoError(t, err)
			assert.Equal(t, other, got)
		})
	}
}

func TestWorktreePathForBranchPrecomposedUnicode(t *testing.T) {
	t.Parallel()
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo := filepath.Join(root, "repo")
	wt := filepath.Join(root, "wt")
	git(t, root, "init", "-q", repo)
	commitFile(t, repo, "a.txt")
	nfcBranch := "fix/cr\u00e8me"
	nfdBranch := "fix/cre\u0300me"
	git(t, repo, "worktree", "add", "-q", "-b", nfcBranch, wt)

	git(t, repo, "config", "core.precomposeunicode", "true")
	got, ok, err := WorktreePathForBranch(t.Context(), repo, nfdBranch)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, wt, got)

	git(t, repo, "config", "core.precomposeunicode", "false")
	_, ok, err = WorktreePathForBranch(t.Context(), repo, nfdBranch)
	require.NoError(t, err)
	assert.False(t, ok)

	if runtime.GOOS != "darwin" {
		// When a distinct NFD branch ref exists, lookup must not match the NFC worktree.
		git(t, repo, "config", "core.precomposeunicode", "true")
		git(t, repo, "branch", nfdBranch)
		_, ok, err = WorktreePathForBranch(t.Context(), repo, nfdBranch)
		require.NoError(t, err)
		assert.False(t, ok)

		// A mixed spelling must not match an NFD-only worktree.
		nfdTwo := "fix/a\u0301-e\u0301"
		mixedTwo := "fix/\u00e1-e\u0301"
		wtNFD := filepath.Join(root, "wt-nfd")
		git(t, repo, "worktree", "add", "-q", "-b", nfdTwo, wtNFD)
		_, ok, err = WorktreePathForBranch(t.Context(), repo, mixedTwo)
		require.NoError(t, err)
		assert.False(t, ok)
	}

	// Trailing U+00A0 (NBSP) is a valid Git branch byte and must not be stripped.
	nbspBranch := "fix/nbsp\u00a0"
	wtNBSP := filepath.Join(root, "wt-nbsp")
	git(t, repo, "worktree", "add", "-q", "-b", nbspBranch, wtNBSP)
	git(t, repo, "config", "core.precomposeunicode", "true")
	_, ok, err = WorktreePathForBranch(t.Context(), repo, "fix/nbsp")
	require.NoError(t, err)
	assert.False(t, ok)
	got, ok, err = WorktreePathForBranch(t.Context(), repo, nbspBranch)
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, wtNBSP, got)
}
