package managedworktree

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRestoreTrustedCheckoutRunsRepositoryHooksAgain(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	repo := initLifecycleRepo(t)
	lifecycleGit(t, repo, "branch", "topic")
	marker := filepath.Join(t.TempDir(), "pre-commit-ran")
	hooksDir := lifecycleGit(t, repo, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
	require.NoError(os.MkdirAll(hooksDir, 0o755))
	require.NoError(writeExecutableFixtureFile(filepath.Join(hooksDir, "pre-commit"),
		[]byte("#!/bin/sh\n: > '"+marker+"'\n"))) //nolint:gosec // Git runs hooks only when executable.
	lifecycleGit(t, repo, "config", "filter.owned.clean", "cat")
	lifecycleGit(t, repo, "config", "filter.owned.required", "true")
	lifecycleGit(t, repo, "config", "merge.owned.driver", "true")
	lifecycleGit(t, repo, "config", "diff.owned.command", "true")

	path := filepath.Join(t.TempDir(), "topic")
	_, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
		ProjectRoot: repo, Branch: "topic", Path: path,
		Mode: CheckoutExistingBranch, Checkout: CheckoutIsolated,
		Runner: lifecycleTestRunner(t),
	})
	require.NoError(err)
	lifecycleGit(t, path, "config", "--worktree", "push.default", "current")
	lifecycleGit(t, path, "commit", "-q", "--allow-empty", "-m", "isolated")
	require.NoFileExists(marker, "isolation disables repository hooks")

	require.NoError(RestoreTrustedCheckout(t.Context(), RestoreTrustedCheckoutOptions{
		Path: path, Runner: lifecycleTestRunner(t),
	}))

	lifecycleGit(t, path, "commit", "-q", "--allow-empty", "-m", "trusted")
	assert.FileExists(marker, "restored worktree runs repository hooks")
	assert.Equal("cat", worktreeConfig(t, path, "filter.owned.clean"))
	assert.Equal("true", worktreeConfig(t, path, "filter.owned.required"))
	assert.Equal("true", worktreeConfig(t, path, "merge.owned.driver"))
	assert.Equal("true", worktreeConfig(t, path, "diff.owned.command"))
	assert.Equal("current", worktreeOnlyConfig(t, path, "push.default"),
		"settings the user added stay")
	assert.Equal("push.default=current", lifecycleGit(t, path, "config", "--worktree", "--list"),
		"no isolation entries remain")
}

func TestRestoreTrustedCheckoutLeavesSharedConfigWithoutWorktreeConfig(t *testing.T) {
	isolateLifecycleGitConfig(t)
	repo := initLifecycleRepo(t)
	// Git ignores the extension outside repository config.
	lifecycleGit(t, repo, "config", "--global", "extensions.worktreeConfig", "true")
	path := filepath.Join(t.TempDir(), "plain")
	lifecycleGit(t, repo, "worktree", "add", "-q", "-b", "plain", path)
	lifecycleGit(t, repo, "config", "core.fsmonitor", "false")

	require.NoError(t, RestoreTrustedCheckout(t.Context(), RestoreTrustedCheckoutOptions{
		Path: path, Runner: lifecycleTestRunner(t),
	}))

	assert.Equal(t, "false", worktreeConfig(t, repo, "core.fsmonitor"))
}

func createIsolatedTopic(t *testing.T, root string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "topic")
	_, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
		ProjectRoot: root, Branch: "topic", Path: path,
		Mode: CheckoutExistingBranch, Checkout: CheckoutIsolated,
		Runner: lifecycleTestRunner(t),
	})
	require.NoError(t, err)
	return path
}

func TestRestoreTrustedCheckoutKeepsValuesTheUserChanged(t *testing.T) {
	assert := assert.New(t)
	repo := initLifecycleRepo(t)
	lifecycleGit(t, repo, "branch", "topic")
	lifecycleGit(t, repo, "config", "filter.owned.clean", "cat")
	lifecycleGit(t, repo, "config", "merge.owned.driver", "true")
	path := createIsolatedTopic(t, repo)

	edited := strings.Replace(worktreeOnlyConfig(t, path, "merge.owned.driver"), "--diff3", "--zdiff3", 1)
	lifecycleGit(t, path, "config", "--worktree", "merge.owned.driver", edited)
	lifecycleGit(t, path, "config", "--worktree", "core.fsmonitor", "user-monitor")
	lifecycleGit(t, path, "config", "--worktree", "core.hooksPath", ".git/kit-managed/empty-hooks")
	// From the main checkout the relative value names the real isolation directory.
	t.Chdir(repo)
	lifecycleGit(t, path, "config", "--worktree", "--add", "filter.owned.clean", "user-clean")

	require.NoError(t, RestoreTrustedCheckout(t.Context(), RestoreTrustedCheckoutOptions{
		Path: path, Runner: lifecycleTestRunner(t),
	}))

	assert.Equal(edited, worktreeOnlyConfig(t, path, "merge.owned.driver"))
	assert.Equal("user-monitor", worktreeOnlyConfig(t, path, "core.fsmonitor"))
	assert.Equal("\x00user-clean\x00", lifecycleGit(t, path, "config", "--worktree", "--null", "--get-all", "filter.owned.clean"),
		"a key with any user value keeps every value")
	assert.Equal(".git/kit-managed/empty-hooks", worktreeOnlyConfig(t, path, "core.hooksPath"),
		"a relative hooks path is a user edit")
	assert.Empty(worktreeOnlyConfig(t, path, "filter.owned.required"))
}

func TestRestoreTrustedCheckoutAfterSymlinkedProjectRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory symlinks need extra privileges on Windows")
	}
	for _, removeHooksPath := range []bool{false, true} {
		t.Run(map[bool]string{false: "hooks path kept", true: "hooks path removed"}[removeHooksPath], func(t *testing.T) {
			restoreAfterSymlinkedProjectRoot(t, removeHooksPath)
		})
	}
}

func restoreAfterSymlinkedProjectRoot(t *testing.T, removeHooksPath bool) {
	t.Helper()
	repo := initLifecycleRepo(t)
	lifecycleGit(t, repo, "branch", "topic")
	lifecycleGit(t, repo, "config", "merge.owned.driver", "true")
	alias := filepath.Join(t.TempDir(), "alias")
	require.NoError(t, os.Symlink(repo, alias))
	path := createIsolatedTopic(t, alias)
	require.NotEqual(t, "true", worktreeConfig(t, path, "merge.owned.driver"))
	if removeHooksPath {
		lifecycleGit(t, path, "config", "--worktree", "--unset", "core.hooksPath")
	}

	require.NoError(t, RestoreTrustedCheckout(t.Context(), RestoreTrustedCheckoutOptions{
		Path: path, Runner: lifecycleTestRunner(t),
	}))

	assert.Equal(t, "true", worktreeConfig(t, path, "merge.owned.driver"))
}

func TestIsSafeMergeDriverCommand(t *testing.T) {
	dir := "/repo/.git/kit-managed/empty-hooks"
	for _, test := range []struct {
		name  string
		value string
		want  bool
	}{
		{name: "generated", value: safeMergeDriverCommand("/usr/bin/git", dir), want: true},
		{name: "other pinned git", value: safeMergeDriverCommand("/opt/Git's/git", dir), want: true},
		{name: "other classifier", value: safeMergeDriverCommand("/usr/bin/git", "/elsewhere")},
		{name: "shell expression for git", value: strings.ReplaceAll(
			safeMergeDriverCommand("/usr/bin/git", dir), "'/usr/bin/git'", `"${TRUSTED_GIT}"`)},
		{name: "relative git", value: safeMergeDriverCommand("git", dir)},
	} {
		t.Run(test.name, func(t *testing.T) {
			assert.Equal(t, test.want, isSafeMergeDriverCommand(test.value, []string{dir}))
		})
	}
}
