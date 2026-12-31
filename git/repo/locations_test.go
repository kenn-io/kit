package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gitcmd "go.kenn.io/kit/git/cmd"
)

// The functions here ask Git one question per process. The package asks
// several at once, and its answers must stay the same everywhere.

func referenceMainRoot(ctx context.Context, path string) (string, error) {
	gitDirOut, err := runner.Output(ctx, path, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", fmt.Errorf("git rev-parse --absolute-git-dir: %w", err)
	}
	gitDir := NormalizePath(string(gitDirOut))
	commonDirOut, err := runner.Output(ctx, gitDir, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-common-dir: %w", err)
	}
	commonDir := NormalizePath(string(commonDirOut))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(gitDir, commonDir)
	}
	if gitDir != commonDir {
		bareOut, err := runner.Output(ctx, "", "config", "--file", filepath.Join(commonDir, "config"), "--bool", "core.bare")
		if err == nil && strings.TrimSpace(string(bareOut)) == "true" {
			return Root(ctx, path)
		}
		if filepath.Base(commonDir) == ".git" {
			return filepath.Dir(commonDir), nil
		}
		out, err := runner.Output(ctx, "", "config", "--file", filepath.Join(commonDir, "config"), "core.worktree")
		if err != nil {
			return "", fmt.Errorf("git config core.worktree for submodule worktree: %w", err)
		}
		worktree := NormalizePath(string(out))
		if !filepath.IsAbs(worktree) {
			worktree = filepath.Join(commonDir, worktree)
		}
		return filepath.Clean(worktree), nil
	}
	return Root(ctx, path)
}

func referenceHooksPath(ctx context.Context, repoPath string) (string, error) {
	out, err := runner.Output(ctx, repoPath, "rev-parse", "--git-path", "hooks")
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-path hooks: %w", err)
	}
	hooksPath := NormalizePath(string(out))
	if filepath.IsAbs(hooksPath) {
		return hooksPath, nil
	}
	bareOut, err := runner.Output(ctx, repoPath, "rev-parse", "--is-bare-repository")
	if err == nil && strings.TrimSpace(string(bareOut)) == "true" {
		gitDirOut, err := runner.Output(ctx, repoPath, "rev-parse", "--absolute-git-dir")
		if err != nil {
			return "", fmt.Errorf("git rev-parse --absolute-git-dir: %w", err)
		}
		return filepath.Join(NormalizePath(string(gitDirOut)), hooksPath), nil
	}
	// git reports the path relative to repoPath, which may be a
	// subdirectory; rebase it onto the worktree root.
	prefix, err := runner.Output(ctx, repoPath, "rev-parse", "--show-prefix")
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-prefix: %w", err)
	}
	hooksPath = filepath.Join(NormalizePath(string(prefix)), hooksPath)
	if root, err := Root(ctx, repoPath); err == nil && hasTrackedHooksDir(ctx, root, hooksPath) {
		return filepath.Join(root, hooksPath), nil
	}
	root, err := referenceMainRoot(ctx, repoPath)
	if err != nil {
		return "", fmt.Errorf("resolve main repo root for hooks path: %w", err)
	}
	return filepath.Join(root, hooksPath), nil
}

func referenceDefaultBranch(ctx context.Context, repoPath string) (string, error) {
	out, err := runner.Output(ctx, repoPath, "symbolic-ref", "refs/remotes/origin/HEAD")
	if err == nil {
		branch := strings.TrimPrefix(strings.TrimSpace(string(out)), "refs/remotes/origin/")
		if branch != "" && RefExists(ctx, repoPath, "refs/remotes/origin/"+branch) {
			return "origin/" + branch, nil
		}
		if branch != "" && RefExists(ctx, repoPath, "refs/heads/"+branch) {
			return branch, nil
		}
	}
	for _, branch := range []string{"main", "master"} {
		if RefExists(ctx, repoPath, "refs/heads/"+branch) {
			return branch, nil
		}
	}
	return "", errors.New("could not detect default branch")
}

// fixtureGit ignores the caller's repository bindings and configuration.
var fixtureGit = gitcmd.New().
	WithConfig("user.name", "Test").
	WithConfig("user.email", "test@example.com").
	WithConfig("protocol.file.allow", "always").
	WithConfig("init.defaultBranch", "main")

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	_, err := fixtureGit.Output(t.Context(), dir, args...)
	require.NoError(t, err)
}

func commitFile(t *testing.T, dir, name string) {
	t.Helper()
	path := filepath.Join(dir, name)
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, []byte(name), 0o600))
	git(t, dir, "add", "-f", name)
	git(t, dir, "commit", "-q", "-m", "Add "+name)
}

// layouts builds checkouts of every kind below root and returns their paths.
func layouts(t *testing.T, root string) map[string]string {
	t.Helper()
	at := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	newRepo := func(name string) {
		git(t, root, "init", "-q", name)
		commitFile(t, at(name), "sub/dir/file.txt")
		commitFile(t, at(name), ".githooks/pre-commit")
	}
	newRepo("plain")
	git(t, at("plain"), "worktree", "add", "-q", "-b", "linked", at("linked"))
	git(t, at("plain"), "worktree", "add", "-q", "-b", "inside", at("plain", "nested", "tree"))
	git(t, root, "clone", "-q", "--bare", "plain", "bare.git")
	git(t, at("bare.git"), "worktree", "add", "-q", "-b", "from-bare", at("bare-linked"))
	git(t, root, "clone", "-q", "plain", "clone")
	git(t, root, "init", "-q", "--separate-git-dir", at("separate.git"), "separate")
	commitFile(t, at("separate"), "file.txt")
	git(t, root, "init", "-q", "unborn")
	newRepo("super")
	git(t, at("super"), "submodule", "add", "-q", at("plain"), "module")
	git(t, at("super"), "commit", "-q", "-m", "Add submodule")
	git(t, at("super", "module"), "worktree", "add", "-q", "-b", "module-linked", at("module-linked"))
	newRepo("relative")
	git(t, at("relative"), "worktree", "add", "-q", "-b", "relative-linked", at("relative-linked"))
	require.NoError(t, os.WriteFile(at("relative-linked", ".git"), []byte("gitdir: ../relative/.git/worktrees/relative-linked\n"), 0o600))
	require.NoError(t, os.Mkdir(at("nothing"), 0o755))
	require.NoError(t, os.WriteFile(at("nothing", ".git"), []byte("gitdir: missing\n"), 0o600))

	newRepo("ends-with--kit-")

	paths := map[string]string{
		"path like an option":     at("ends-with--kit-"),
		"plain checkout":          at("plain"),
		"folder in a checkout":    at("plain", "sub", "dir"),
		"git directory":           at("plain", ".git"),
		"linked worktree":         at("linked"),
		"folder in a worktree":    at("linked", "sub", "dir"),
		"worktree in a checkout":  at("plain", "nested", "tree"),
		"relative worktree":       at("relative-linked"),
		"bare repository":         at("bare.git"),
		"worktree of a bare one":  at("bare-linked"),
		"clone with origin/HEAD":  at("clone"),
		"separate git directory":  at("separate"),
		"no commits":              at("unborn"),
		"submodule":               at("super", "module"),
		"folder in a submodule":   at("super", "module", "sub"),
		"worktree of a submodule": at("module-linked"),
		"not a repository":        at("nothing"),
		"missing folder":          at("missing"),
	}
	if runtime.GOOS != "windows" {
		newRepo("line\nbreak")
		paths["line break in the path"] = at("line\nbreak", "sub")
		newRepo("ends in a line break\n--kit-\n")
		paths["line that looks like an option"] = at("ends in a line break\n--kit-\n")
	}
	for name, target := range map[string][2]string{
		"link to a checkout":   {at("plain"), "sub"},
		"link into a checkout": {at("plain", "sub"), "dir"},
		"link to a worktree":   {at("linked"), "sub"},
	} {
		link := at(strings.ReplaceAll(name, " ", "-"))
		if err := os.Symlink(target[0], link); err == nil {
			paths[name], paths[name+", folder"] = link, filepath.Join(link, target[1])
		}
	}
	return paths
}

func assertSameAnswer(t *testing.T, what string, ask, reference func(context.Context, string) (string, error), path string) {
	t.Helper()
	want, wantErr := reference(t.Context(), path)
	got, gotErr := ask(t.Context(), path)
	assert.Equal(t, want, got, what)
	assert.Equal(t, wantErr == nil, gotErr == nil, "%s: want error %v, got %v", what, wantErr, gotErr)
}

func TestLocationsMatchSeparateQuestions(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	paths := layouts(t, root)
	absolute := filepath.Join(root, "shared-hooks")
	// core.hooksPath does not depend on how the checkout was reached.
	withHooksPath := map[string]bool{
		"plain checkout": true, "folder in a checkout": true, "linked worktree": true,
		"folder in a worktree": true, "bare repository": true, "submodule": true, "link to a checkout, folder": true,
	}
	for _, hooks := range []string{"", ".githooks", "untracked/hooks", ".git/hooks", absolute} {
		t.Run("core.hooksPath="+strings.ReplaceAll(filepath.Base(hooks), ".", ""), func(t *testing.T) {
			if hooks != "" {
				for _, repo := range []string{"plain", "bare.git", filepath.Join("super", "module")} {
					git(t, filepath.Join(root, repo), "config", "core.hooksPath", filepath.ToSlash(hooks))
				}
			}
			for name, path := range paths {
				if hooks != "" && !withHooksPath[name] {
					continue
				}
				t.Run(name, func(t *testing.T) {
					t.Parallel()
					if hooks == "" {
						assertSameAnswer(t, "MainRoot", MainRoot, referenceMainRoot, path)
					}
					assertSameAnswer(t, "HooksPath", HooksPath, referenceHooksPath, path)
				})
			}
		})
	}
}

func TestDefaultBranchMatchesSeparateQuestions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const originHead = "refs/remotes/origin/HEAD"
	for name, setup := range map[string][][]string{
		"only main":                       {},
		"only master":                     {{"branch", "-m", "master"}},
		"both":                            {{"branch", "master"}},
		"neither":                         {{"branch", "-m", "trunk"}},
		"below main":                      {{"branch", "-m", "main/feature"}},
		"tag main":                        {{"tag", "main"}, {"branch", "-m", "trunk"}},
		"detached":                        {{"checkout", "-q", "--detach"}},
		"origin trunk":                    {{"update-ref", "refs/remotes/origin/trunk", "HEAD"}, {"symbolic-ref", originHead, "refs/remotes/origin/trunk"}},
		"origin nested":                   {{"update-ref", "refs/remotes/origin/team/trunk", "HEAD"}, {"symbolic-ref", originHead, "refs/remotes/origin/team/trunk"}},
		"origin gone":                     {{"symbolic-ref", originHead, "refs/remotes/origin/gone"}},
		"origin gone, local kept":         {{"branch", "trunk"}, {"symbolic-ref", originHead, "refs/remotes/origin/trunk"}},
		"origin points to a local branch": {{"branch", "trunk"}, {"symbolic-ref", originHead, "refs/heads/trunk"}},
		"origin is a commit":              {{"update-ref", originHead, "HEAD"}},
		"origin without HEAD":             {{"update-ref", "refs/remotes/origin/main", "HEAD"}, {"branch", "-m", "trunk"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(root, strings.NewReplacer(" ", "-", ",", "").Replace(name))
			git(t, root, "init", "-q", dir)
			commitFile(t, dir, "file.txt")
			for _, args := range setup {
				git(t, dir, args...)
			}
			assertSameAnswer(t, "DefaultBranch", DefaultBranch, referenceDefaultBranch, dir)
		})
	}
	t.Run("not a repository", func(t *testing.T) {
		assertSameAnswer(t, "DefaultBranch", DefaultBranch, referenceDefaultBranch, filepath.Join(root, "missing"))
	})
}

func TestLocationFromGitWithoutPathFormat(t *testing.T) {
	t.Parallel()
	const next = "--mark"
	answers := func(answers ...string) string { return strings.Join(answers, "\n"+next+"\n") + "\n" }
	root, err := filepath.Abs("checkout")
	require.NoError(t, err)

	loc, err := parseLocation(answers(".git/hooks", "", "false", filepath.Join(root, ".git"), filepath.Join(root, ".git"), root), next)
	require.NoError(t, err)
	assert.Equal(t, root, loc.topLevel)

	for name, out := range map[string]string{
		"checkout":             answers(".git/hooks", "", "false", "--path-format=absolute\n.git", ".git", root),
		"folder in a checkout": answers("../.git/hooks", "sub/", "false", "--path-format=absolute\n"+filepath.Join(root, ".git"), "../.git", root),
		"linked worktree":      answers(filepath.Join(root, ".git", "hooks"), "", "false", "--path-format=absolute\n"+filepath.Join(root, ".git", "worktrees", "wt"), filepath.Join(root, ".git"), root),
	} {
		_, err := parseLocation(out, next)
		require.ErrorContains(t, err, "Git 2.31 or later is required", name)
	}
}
