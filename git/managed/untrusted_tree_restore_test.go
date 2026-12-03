package managedworktree

import (
	"os"
	"path/filepath"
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
	require.NoError(os.WriteFile(filepath.Join(hooksDir, "pre-commit"),
		[]byte("#!/bin/sh\n: > '"+marker+"'\n"), 0o755)) //nolint:gosec // Git runs hooks only when executable.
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
	repo := initLifecycleRepo(t)
	path := filepath.Join(t.TempDir(), "plain")
	lifecycleGit(t, repo, "worktree", "add", "-q", "-b", "plain", path)
	lifecycleGit(t, repo, "config", "core.fsmonitor", "false")

	require.NoError(t, RestoreTrustedCheckout(t.Context(), RestoreTrustedCheckoutOptions{
		Path: path, Runner: lifecycleTestRunner(t),
	}))

	assert.Equal(t, "false", worktreeConfig(t, repo, "core.fsmonitor"))
}
