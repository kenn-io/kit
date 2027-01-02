package managedworktree

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/fslink"
	gitcmd "go.kenn.io/kit/git/cmd"
	"go.kenn.io/kit/git/internal/shellquote"
)

func TestDeferredCheckoutRollbackPreservesChanges(t *testing.T) {
	t.Parallel()
	for _, checkout := range []CheckoutPolicy{CheckoutTrusted, CheckoutIsolated} {
		for _, state := range []string{"untouched", "inspected", "untracked", "ignored", "empty-directory", "staged-only", "staged-deletion", "materialized", "edited"} {
			t.Run(map[CheckoutPolicy]string{CheckoutTrusted: "native", CheckoutIsolated: "isolated"}[checkout]+"/"+state, func(t *testing.T) {
				t.Parallel()
				root := initLifecycleRepo(t)
				require.NoError(t, os.WriteFile(filepath.Join(root, "tracked"), []byte("original\n"), 0o600))
				lifecycleGit(t, root, "add", ".")
				lifecycleGit(t, root, "commit", "-m", "tracked file")
				created, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
					ProjectRoot: root, Path: filepath.Join(t.TempDir(), "checkout"), Branch: "topic",
					NoCheckout: true, Checkout: checkout, Runner: lifecycleTestRunner(t),
				})
				require.NoError(t, err)
				registration := lifecycleGit(t, created.Path, "rev-parse", "--absolute-git-dir")
				note := filepath.Join(created.Path, "note")
				switch state {
				case "inspected":
					lifecycleGit(t, created.Path, "status", "--porcelain")
				case "untracked", "ignored", "staged-only":
					require.NoError(t, os.WriteFile(note, []byte("preserve\n"), 0o600))
					switch state {
					case "ignored":
						require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "info", "exclude"), []byte("note\n"), 0o600))
					case "staged-only":
						lifecycleGit(t, created.Path, "add", "note")
						require.NoError(t, os.Remove(note))
					}
				case "empty-directory":
					require.NoError(t, os.Mkdir(note, 0o755))
				case "staged-deletion":
					lifecycleGit(t, created.Path, "read-tree", "--empty")
				case "materialized", "edited":
					lifecycleGit(t, created.Path, "reset", "--hard", "HEAD")
					if state == "edited" {
						require.NoError(t, os.WriteFile(filepath.Join(created.Path, "tracked"), []byte("preserve\n"), 0o600))
					}
				}
				remaining, err := created.Rollback(t.Context())
				if state == "untouched" || state == "inspected" || state == "materialized" {
					require.NoError(t, err)
					assert.Empty(t, remaining)
					assert.NoDirExists(t, created.Path)
					assert.NoDirExists(t, registration)
					assert.False(t, branchExistsInRepo(t, root, "topic"))
					return
				}
				require.ErrorIs(t, err, ErrWorktreeCleanupIncomplete)
				assert.Equal(t, created.Path, remaining.Path)
				assert.DirExists(t, registration)
				assert.True(t, branchExistsInRepo(t, root, "topic"))
				switch state {
				case "untracked", "ignored":
					contents, err := os.ReadFile(note)
					require.NoError(t, err)
					assert.Equal(t, "preserve\n", string(contents))
				case "empty-directory":
					assert.DirExists(t, note)
				case "staged-only":
					assert.Equal(t, "preserve", lifecycleGit(t, created.Path, "show", ":note"))
				case "staged-deletion":
					assert.Equal(t, "D\ttracked", lifecycleGit(t, created.Path, "diff", "--cached", "--name-status"))
				case "edited":
					contents, err := os.ReadFile(filepath.Join(created.Path, "tracked"))
					require.NoError(t, err)
					assert.Equal(t, "preserve\n", string(contents))
				}
			})
		}
	}
}

// A caller keeps a record of the branch while the result names one, so a branch
// that Git never created must not appear.
func TestCanceledAddReportsBranchOnlyIfItExists(t *testing.T) {
	t.Parallel()
	for _, exists := range []bool{false, true} {
		t.Run(map[bool]string{false: "not created", true: "created"}[exists], func(t *testing.T) {
			t.Parallel()
			root := initLifecycleRepo(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result, err := CreateWorktreeOnDisk(ctx, CreateWorktreeOptions{
				ProjectRoot: root, Path: filepath.Join(t.TempDir(), "checkout"), Branch: "topic", Runner: lifecycleTestRunner(t),
				RunGit: func(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
					if len(args) > 1 && args[0] == "worktree" && args[1] == "add" {
						if exists {
							lifecycleGit(t, root, "branch", "topic")
						}
						cancel()
					}
					return runner.Output(ctx, dir, args...)
				},
			})

			require.ErrorIs(t, err, context.Canceled)
			assert.Empty(t, result.Path)
			assert.Equal(t, exists, result.BranchCreated)
			assert.Equal(t, exists, result.Branch != "")
		})
	}
}

// Serialize branch-existence inspection after canceled or output-limited deletion.
func TestCleanupReportsBranchDeletedBeforeExecutionError(t *testing.T) {
	for _, failure := range []string{"output-limit", "cancellation"} {
		for _, rollback := range []bool{false, true} {
			t.Run(failure+"/"+map[bool]string{false: "remove", true: "rollback"}[rollback], func(t *testing.T) {
				root := initLifecycleRepo(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				wantErr := gitcmd.ErrStdoutLimitExceeded
				if failure == "cancellation" {
					wantErr = context.Canceled
				}
				runGit := func(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
					deleting := len(args) > 1 && args[0] == "branch" && args[1] == "-D"
					if deleting && failure == "output-limit" {
						runner.StdoutLimit = 1
					}
					out, stderr, err := runner.Run(ctx, dir, nil, args...)
					if deleting && failure == "cancellation" && err == nil {
						cancel()
						err = ctx.Err()
					}
					return append(out, stderr...), err
				}
				created, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
					ProjectRoot: root, Path: filepath.Join(t.TempDir(), "checkout"), Branch: "topic", Runner: lifecycleTestRunner(t), RunGit: runGit,
				})
				require.NoError(t, err)
				if rollback {
					remaining, err := created.Rollback(ctx, RollbackFreshOwned)
					require.ErrorIs(t, err, wantErr)
					assert.Empty(t, remaining)
				} else {
					lifecycleGit(t, root, "branch", "later")
					result, err := RemoveWorktreeFromDisk(ctx, RemoveWorktreeOptions{
						ProjectRoot: root, Path: created.Path, Branch: "topic", Force: true, Runner: lifecycleTestRunner(t), RunGit: runGit,
						Branches: []BranchRemoval{{Name: "topic", Force: true}, {Name: "later", Force: true}},
					})
					require.ErrorIs(t, err, wantErr)
					assert.Equal(t, []string{"topic"}, result.BranchesRemoved)
					assert.Equal(t, []string{"later"}, result.BranchesRemaining)
					assert.Equal(t, "later", result.Remaining.Branch)
					assert.True(t, branchExistsInRepo(t, root, "later"))
				}
				assert.NoDirExists(t, created.Path)
				assert.False(t, branchExistsInRepo(t, root, "topic"))
			})
		}
	}
}

func TestRemoveMissingWorktreeThroughLinkedParent(t *testing.T) {
	t.Parallel()
	root := initLifecycleRepo(t)
	base := t.TempDir()
	actual := filepath.Join(base, "actual")
	alias := filepath.Join(base, "alias")
	require.NoError(t, os.Mkdir(actual, 0o700))
	_, err := fslink.LinkDir(actual, alias)
	require.NoError(t, err)
	path := filepath.Join(alias, "checkout")
	lifecycleGit(t, root, "worktree", "add", "-b", "topic", path)
	registration := filepath.Clean(lifecycleGit(t, path, "rev-parse", "--absolute-git-dir"))
	require.NoError(t, os.RemoveAll(path))
	result, err := RemoveWorktreeFromDisk(t.Context(), RemoveWorktreeOptions{
		ProjectRoot: root, Path: path, Branch: "topic", RemoveBranch: true, Runner: lifecycleTestRunner(t),
	})
	require.NoError(t, err)
	assert.True(t, result.RegistrationRemoved)
	assert.NoDirExists(t, registration)
	assert.False(t, branchExistsInRepo(t, root, "topic"))
}

func TestRollbackPoliciesPreserveUnownedArtifacts(t *testing.T) {
	t.Parallel()
	for _, policy := range []RollbackPolicy{RollbackUnchanged, RollbackFreshOwned} {
		for _, replacement := range []string{"directory", "repository", "registration", "unverified"} {
			t.Run(map[RollbackPolicy]string{RollbackUnchanged: "unchanged", RollbackFreshOwned: "fresh"}[policy]+"/"+replacement, func(t *testing.T) {
				t.Parallel()
				root := initLifecycleRepo(t)
				path := filepath.Join(t.TempDir(), "checkout")
				result, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
					ProjectRoot: root, Path: path, Branch: "topic", Runner: lifecycleTestRunner(t),
					FailureCleanup: CleanupDeferred,
					RunGit: func(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
						stdout, stderr, err := runner.Run(ctx, dir, nil, args...)
						if replacement == "unverified" && slices.Contains(args, "--absolute-git-dir") {
							return stdout, errors.New("fixture evidence failure")
						}
						return append(stdout, stderr...), err
					},
				})
				if replacement == "unverified" {
					require.Error(t, err)
				} else {
					require.NoError(t, err)
				}
				oid := lifecycleGit(t, root, "rev-parse", "topic")
				switch replacement {
				case "directory":
					require.NoError(t, os.Rename(path, path+"-original"))
					require.NoError(t, os.Mkdir(path, 0o700))
				case "repository":
					require.NoError(t, os.Rename(path, path+"-original"))
					other := initLifecycleRepo(t)
					require.NoError(t, os.Rename(other, path))
				case "registration":
					registration := lifecycleGit(t, path, "rev-parse", "--absolute-git-dir")
					require.NoError(t, os.Rename(registration, registration+"-original"))
					require.NoError(t, os.CopyFS(registration, os.DirFS(registration+"-original")))
				}
				remaining, err := result.Rollback(t.Context(), policy)
				require.ErrorIs(t, err, ErrWorktreeCleanupIncomplete)
				assert.True(t, remaining.Unverified)
				assert.Equal(t, path, remaining.Path)
				assert.DirExists(t, path)
				assert.Equal(t, oid, lifecycleGit(t, root, "rev-parse", "topic"))
			})
		}
	}
}

func TestFreshRollbackDeletesOnlyAcquiredBranch(t *testing.T) {
	t.Parallel()
	root := initLifecycleRepo(t)
	lifecycleGit(t, root, "branch", "keep")
	result, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
		ProjectRoot: root, Path: filepath.Join(t.TempDir(), "checkout"), Branch: "owned", Runner: lifecycleTestRunner(t),
	})
	require.NoError(t, err)
	path := result.Path
	lifecycleGit(t, path, "checkout", "keep")
	require.NoError(t, os.WriteFile(filepath.Join(path, "setup-output"), []byte("partial setup"), 0o600))
	result.Path, result.Branch, result.BranchCreated = root, "main", false
	remaining, err := result.Rollback(t.Context(), RollbackFreshOwned)
	require.NoError(t, err)
	assert.Empty(t, remaining)
	assert.NoDirExists(t, path)
	assert.False(t, branchExistsInRepo(t, root, "owned"))
	assert.True(t, branchExistsInRepo(t, root, "keep"))
	assert.DirExists(t, root)
}

func TestBranchCleanupWaitsForCheckoutRemoval(t *testing.T) {
	t.Parallel()
	root := initLifecycleRepo(t)
	created, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
		ProjectRoot: root, Path: filepath.Join(t.TempDir(), "checkout"), Branch: "topic", Runner: lifecycleTestRunner(t),
	})
	require.NoError(t, err)
	failure := errors.New("fixture remove failure")
	result, err := RemoveWorktreeFromDisk(t.Context(), RemoveWorktreeOptions{
		ProjectRoot: root, Path: created.Path, Branch: "topic", Force: true, Runner: lifecycleTestRunner(t),
		Branches: []BranchRemoval{{Name: "topic", Force: true}},
		RunGit: func(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
			if len(args) > 1 && args[0] == "worktree" && args[1] == "remove" {
				return nil, failure
			}
			stdout, stderr, err := runner.Run(ctx, dir, nil, args...)
			return append(stdout, stderr...), err
		},
	})
	require.ErrorIs(t, err, failure)
	assert.False(t, result.CheckoutRemoved)
	assert.False(t, result.RegistrationRemoved)
	assert.Empty(t, result.BranchesRemoved)
	assert.DirExists(t, created.Path)
	assert.True(t, branchExistsInRepo(t, root, "topic"))
}

func TestRemovalReportsPartialArtifacts(t *testing.T) {
	t.Parallel()
	root := initLifecycleRepo(t)
	created, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
		ProjectRoot: root, Path: filepath.Join(t.TempDir(), "checkout"), Branch: "topic", Runner: lifecycleTestRunner(t),
	})
	require.NoError(t, err)
	failure := errors.New("fixture residual directory")
	result, err := RemoveWorktreeFromDisk(t.Context(), RemoveWorktreeOptions{
		ProjectRoot: root, Path: created.Path, Branch: "topic", Force: true, Runner: lifecycleTestRunner(t),
		Branches: []BranchRemoval{{Name: "topic", Force: true}},
		RunGit: func(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
			stdout, stderr, err := runner.Run(ctx, dir, nil, args...)
			if err == nil && len(args) > 1 && args[0] == "worktree" && args[1] == "remove" {
				err = errors.Join(failure, os.Mkdir(created.Path, 0o700))
			}
			return append(stdout, stderr...), err
		},
	})
	require.ErrorIs(t, err, failure)
	assert.False(t, result.CheckoutRemoved)
	assert.True(t, result.RegistrationRemoved)
	assert.Empty(t, result.BranchesRemoved)
	assert.Equal(t, created.Path, result.Remaining.Path)
	assert.Equal(t, "topic", result.Remaining.Branch)
	assert.Empty(t, result.Remaining.Registration)
	assert.DirExists(t, created.Path)
	assert.True(t, branchExistsInRepo(t, root, "topic"))
}

func TestRemovalBranchPolicy(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"merged-only", "force", "changed-oid"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			root := initLifecycleRepo(t)
			created, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
				ProjectRoot: root, Path: filepath.Join(t.TempDir(), "checkout"), Branch: "topic", Runner: lifecycleTestRunner(t),
			})
			require.NoError(t, err)
			old := lifecycleGit(t, created.Path, "rev-parse", "HEAD")
			lifecycleGit(t, created.Path, "commit", "--allow-empty", "-m", "new work")
			head := lifecycleGit(t, created.Path, "rev-parse", "HEAD")
			expected := head
			if kind == "changed-oid" {
				expected = old
			}
			result, err := RemoveWorktreeFromDisk(t.Context(), RemoveWorktreeOptions{
				ProjectRoot: root, Path: created.Path, Branch: "topic", Runner: lifecycleTestRunner(t),
				Branches: []BranchRemoval{{Name: "topic", Force: kind != "merged-only", ExpectedOID: expected}},
			})
			assert.True(t, result.CheckoutRemoved)
			assert.True(t, result.RegistrationRemoved)
			if kind == "force" {
				require.NoError(t, err)
				assert.Equal(t, []string{"topic"}, result.BranchesRemoved)
				assert.False(t, branchExistsInRepo(t, root, "topic"))
			} else {
				require.Error(t, err)
				assert.Empty(t, result.BranchesRemoved)
				assert.Equal(t, head, lifecycleGit(t, root, "rev-parse", "topic"))
			}
		})
	}
}

func TestRollbackPoliciesAfterHeadChanges(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"unstaged", "staged", "advanced-branch", "detached", "attached"} {
		for _, policy := range []RollbackPolicy{RollbackUnchanged, RollbackFreshOwned} {
			if kind == "unstaged" && policy == RollbackFreshOwned {
				continue
			}
			t.Run(kind+"/"+map[RollbackPolicy]string{RollbackUnchanged: "unchanged", RollbackFreshOwned: "fresh"}[policy], func(t *testing.T) {
				t.Parallel()
				root := initLifecycleRepo(t)
				if kind == "attached" {
					lifecycleGit(t, root, "branch", "topic")
				}
				created, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
					ProjectRoot: root, Path: filepath.Join(t.TempDir(), "checkout"), Branch: "topic", Runner: lifecycleTestRunner(t),
				})
				require.NoError(t, err)
				switch kind {
				case "unstaged", "staged":
					require.NoError(t, os.WriteFile(filepath.Join(created.Path, "staged"), []byte("work"), 0o600))
					if kind == "staged" {
						lifecycleGit(t, created.Path, "add", "staged")
					}
				case "advanced-branch":
					require.NoError(t, os.WriteFile(filepath.Join(created.Path, "review.txt"), []byte("keep\n"), 0o644))
					lifecycleGit(t, created.Path, "add", "review.txt")
					lifecycleGit(t, created.Path, "commit", "-m", "work")
				case "detached":
					lifecycleGit(t, created.Path, "checkout", "--detach")
					lifecycleGit(t, created.Path, "commit", "--allow-empty", "-m", "detached work")
				}
				head := lifecycleGit(t, root, "rev-parse", "topic")
				checkoutHead := lifecycleGit(t, created.Path, "rev-parse", "HEAD")
				registration := filepath.Clean(lifecycleGit(t, created.Path, "rev-parse", "--absolute-git-dir"))
				remaining, err := created.Rollback(t.Context(), policy)
				if policy == RollbackUnchanged && kind != "attached" {
					require.ErrorIs(t, err, ErrWorktreeCleanupIncomplete)
					assert.Equal(t, RollbackResult{Path: created.Path, Branch: created.Branch, Registration: registration}, remaining)
					assert.Equal(t, checkoutHead, lifecycleGit(t, created.Path, "rev-parse", "HEAD"))
					assert.Equal(t, head, lifecycleGit(t, root, "rev-parse", "topic"))
					if kind == "advanced-branch" {
						assert.FileExists(t, filepath.Join(created.Path, "review.txt"))
					}
					if kind == "unstaged" || kind == "staged" {
						assert.FileExists(t, filepath.Join(created.Path, "staged"))
					}
				} else if kind == "advanced-branch" {
					require.ErrorIs(t, err, ErrWorktreeCleanupIncomplete)
					assert.Empty(t, remaining.Path)
					assert.Equal(t, "topic", remaining.Branch)
					assert.Equal(t, head, lifecycleGit(t, root, "rev-parse", "topic"))
				} else {
					require.NoError(t, err)
					assert.Empty(t, remaining)
					assert.NoDirExists(t, created.Path)
					assert.Equal(t, kind == "attached", branchExistsInRepo(t, root, "topic"))
				}
			})
		}
	}
}

func TestPreparedHookRetainsExitCause(t *testing.T) {
	t.Parallel()
	root := initLifecycleRepo(t)
	script := writeHookScript(t, root, filepath.Join(t.TempDir(), "hook-output"), 7)
	hook, err := PrepareWorktreeHook(t.Context(), WorktreeHookOptions{
		ProjectRoot: root, Path: root, Script: script, RunHook: testHookRunner(),
	})
	require.NoError(t, err)
	err = hook.Run(t.Context())
	var classified *HookError
	require.ErrorAs(t, err, &classified)
	var process *exec.ExitError
	require.ErrorAs(t, err, &process)
	assert.Equal(t, 7, process.ExitCode())
	assert.Equal(t, 7, classified.ExitCode)
}

func TestRollbackKeepsEvidenceWhenRemovalPreflightFails(t *testing.T) {
	t.Parallel()
	root := initLifecycleRepo(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	rollingBack := false
	created, err := CreateWorktreeOnDisk(ctx, CreateWorktreeOptions{
		ProjectRoot: root, Path: filepath.Join(t.TempDir(), "checkout"), Branch: "topic", Runner: lifecycleTestRunner(t),
		RunGit: func(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
			if rollingBack && len(args) != 0 && args[0] == "check-ref-format" {
				cancel()
			}
			stdout, stderr, err := runner.Run(ctx, dir, nil, args...)
			return append(stdout, stderr...), err
		},
	})
	require.NoError(t, err)
	registration := filepath.Clean(lifecycleGit(t, created.Path, "rev-parse", "--absolute-git-dir"))
	rollingBack = true
	remaining, err := created.Rollback(ctx, RollbackFreshOwned)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, ErrWorktreeCleanupIncomplete)
	assert.Equal(t, created.Path, remaining.Path)
	assert.Equal(t, "topic", remaining.Branch)
	assert.Equal(t, registration, remaining.Registration)
	assert.DirExists(t, created.Path)
	assert.DirExists(t, registration)
	assert.True(t, branchExistsInRepo(t, root, "topic"))
}

// Serialize branch-existence inspection after Git rejects deleting a checked-out branch.
func TestRemoveBranchAfterRegistrationCleanup(t *testing.T) {
	for _, state := range []string{"unused", "checked-out", "changed"} {
		t.Run(state, func(t *testing.T) {
			require := require.New(t)
			root := initLifecycleRepo(t)
			head := lifecycleGit(t, root, "rev-parse", "HEAD")
			lifecycleGit(t, root, "branch", "topic")
			switch state {
			case "checked-out":
				lifecycleGit(t, root, "worktree", "add", filepath.Join(t.TempDir(), "topic"), "topic")
			case "changed":
				lifecycleGit(t, root, "commit", "--allow-empty", "-m", "advance")
				lifecycleGit(t, root, "branch", "-f", "topic", "HEAD")
			}
			removed, err := RemoveBranch(t.Context(), RemoveBranchOptions{ProjectRoot: root, Branch: BranchRemoval{Name: "topic", Force: true, ExpectedOID: head}, Runner: lifecycleTestRunner(t)})
			if state == "unused" {
				require.NoError(err)
				require.True(removed)
				require.False(branchExistsInRepo(t, root, "topic"))
			} else {
				require.Error(err)
				require.False(removed)
				require.True(branchExistsInRepo(t, root, "topic"))
			}
		})
	}
}

func TestRemovalWithoutForceKeepsUncommittedWork(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"nested worktree in an ignored folder", "untracked file that status hides"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := initLifecycleRepo(t)
			outer := filepath.Join(t.TempDir(), "outer")
			lifecycleGit(t, root, "worktree", "add", "-b", "outer", outer)
			work := filepath.Join(outer, "work.txt")
			if name == "nested worktree in an ignored folder" {
				require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "info", "exclude"), []byte("/inner/\n"), 0o600))
				inner := filepath.Join(outer, "inner")
				lifecycleGit(t, root, "worktree", "add", "-b", "inner", inner)
				work = filepath.Join(inner, "work.txt")
				_, err := MoveWorktreeOnDisk(t.Context(), MoveWorktreeOptions{ProjectRoot: root, Source: outer, Path: filepath.Join(t.TempDir(), "moved")})
				require.ErrorContains(t, err, "contains another worktree")
			} else {
				lifecycleGit(t, root, "config", "status.showUntrackedFiles", "no")
			}
			require.NoError(t, os.WriteFile(work, []byte("not committed"), 0o600))
			opts := RemoveWorktreeOptions{ProjectRoot: root, Path: outer, Branch: "outer", Runner: lifecycleTestRunner(t)}
			_, err := RemoveWorktreeFromDisk(t.Context(), opts)
			require.Error(t, err)
			assert.FileExists(t, work)

			opts.Force = true
			_, err = RemoveWorktreeFromDisk(t.Context(), opts)
			require.NoError(t, err)
			assert.NoDirExists(t, outer)
		})
	}
}

func TestRemovalFinishesAfterCancellation(t *testing.T) {
	t.Parallel()
	root := initLifecycleRepo(t)
	path := filepath.Join(t.TempDir(), "checkout")
	lifecycleGit(t, root, "worktree", "add", "-b", "topic", path)
	ctx, cancel := context.WithCancel(t.Context())
	result, err := RemoveWorktreeFromDisk(ctx, RemoveWorktreeOptions{
		ProjectRoot: root, Path: path, Branch: "topic", Runner: lifecycleTestRunner(t),
		RunGit: func(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
			if len(args) > 1 && args[0] == "worktree" && args[1] == "remove" {
				cancel()
			}
			stdout, stderr, err := runner.Run(ctx, dir, nil, args...)
			return append(stdout, stderr...), err
		},
	})
	require.NoError(t, err)
	assert.True(t, result.CheckoutRemoved)
	assert.True(t, result.RegistrationRemoved)
}

func TestForceKeepsFolderWithoutGitFile(t *testing.T) {
	t.Parallel()
	root := initLifecycleRepo(t)
	path := filepath.Join(t.TempDir(), "checkout")
	lifecycleGit(t, root, "worktree", "add", "-b", "topic", path)
	require.NoError(t, os.Remove(filepath.Join(path, ".git")))
	opts := RemoveWorktreeOptions{ProjectRoot: root, Path: path, Branch: "topic", RemoveBranch: true, Force: true, Runner: lifecycleTestRunner(t)}
	_, err := RemoveWorktreeFromDisk(t.Context(), opts)
	require.ErrorContains(t, err, "no .git file")
	assert.DirExists(t, path)

	require.NoError(t, os.RemoveAll(path))
	result, err := RemoveWorktreeFromDisk(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, []string{"topic"}, result.BranchesRemoved)
}

func TestForceKeepsRepositoryInsideWorktree(t *testing.T) {
	t.Parallel()
	root := initLifecycleRepo(t)
	path := filepath.Join(t.TempDir(), "checkout")
	lifecycleGit(t, root, "worktree", "add", "-b", "topic", path)
	inside := filepath.Join(path, "repo")
	require.NoError(t, os.Rename(root, inside))
	lifecycleGit(t, inside, "worktree", "repair", path)
	_, err := RemoveWorktreeFromDisk(t.Context(), RemoveWorktreeOptions{
		ProjectRoot: inside, Path: path, Branch: "topic", Force: true, Runner: lifecycleTestRunner(t),
	})
	require.ErrorContains(t, err, "contains the repository itself")
	assert.DirExists(t, filepath.Join(inside, ".git", "objects"))
}

func TestRemovalDeletesReadOnlyFolders(t *testing.T) {
	t.Parallel()
	root := initLifecycleRepo(t)
	path := filepath.Join(t.TempDir(), "checkout")
	lifecycleGit(t, root, "worktree", "add", "-b", "topic", path)
	makeReadOnlyCache(t, path)
	result, err := RemoveWorktreeFromDisk(t.Context(), RemoveWorktreeOptions{
		ProjectRoot: root, Path: path, Branch: "topic", Force: true, RemoveBranch: true, Runner: lifecycleTestRunner(t),
	})
	require.NoError(t, err)
	assert.True(t, result.RegistrationRemoved)
	assert.NoDirExists(t, path)
}

func makeReadOnlyCache(t *testing.T, dir string) {
	t.Helper()
	cache := filepath.Join(dir, "cache", "module")
	require.NoError(t, os.MkdirAll(cache, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cache, "go.mod"), nil, 0o400))
	require.NoError(t, os.Chmod(cache, 0o500))
	// Let the test's own cleanup work when the removal fails.
	t.Cleanup(func() { _ = os.Chmod(cache, 0o700) })
}

func TestRemovalKeepsUnreadableFolders(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs folder permissions that apply to the current user")
	}
	root := initLifecycleRepo(t)
	path := filepath.Join(t.TempDir(), "checkout")
	lifecycleGit(t, root, "worktree", "add", "-b", "topic", path)
	closed := filepath.Join(path, "closed")
	require.NoError(t, os.Mkdir(closed, 0o700))
	work := filepath.Join(closed, "work.txt")
	require.NoError(t, os.WriteFile(work, []byte("not committed"), 0o600))
	t.Cleanup(func() { _ = os.Chmod(closed, 0o700) })
	opts := RemoveWorktreeOptions{ProjectRoot: root, Path: path, Branch: "topic", Runner: lifecycleTestRunner(t)}
	require.NoError(t, os.WriteFile(filepath.Join(root, ".git", "info", "exclude"), []byte("/closed/\n"), 0o600))
	for _, mode := range []os.FileMode{0o100, 0o400} {
		require.NoError(t, os.Chmod(closed, mode))
		opts.Force = mode == 0o400
		_, err := RemoveWorktreeFromDisk(t.Context(), opts)
		require.Error(t, err)
	}

	require.NoError(t, os.Chmod(closed, 0o700))
	assert.FileExists(t, work)
	_, err := RemoveWorktreeFromDisk(t.Context(), opts)
	require.NoError(t, err, "Git must still know the worktree")
	assert.NoDirExists(t, path)
}

func TestRemovalKeepsSpacesInPath(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows drops spaces at the end of a name")
	}
	root := initLifecycleRepo(t)
	path := filepath.Join(t.TempDir(), "checkout")
	lifecycleGit(t, root, "worktree", "add", "--detach", path)
	lifecycleGit(t, root, "worktree", "add", "--detach", path+" ")
	_, err := RemoveWorktreeFromDisk(t.Context(), RemoveWorktreeOptions{
		ProjectRoot: root, Path: path + " ", Force: true, Runner: lifecycleTestRunner(t),
	})
	require.NoError(t, err)
	assert.DirExists(t, path)
	assert.NoDirExists(t, path+" ")
}

func TestCanceledWorktreeAddCleansUpLockedPartialWorktree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		mode           CheckoutMode
		precreate      bool
		failureCleanup FailureCleanup
		wantCleaned    bool
		wantBranch     bool
	}{
		{name: "new branch cleaned up", mode: CheckoutNewBranch, wantCleaned: true, wantBranch: false},
		{name: "existing branch preserved while worktree cleaned up", mode: CheckoutExistingBranch, precreate: true, wantCleaned: true, wantBranch: true},
		{name: "deferred cleanup keeps partial worktree", mode: CheckoutNewBranch, failureCleanup: CleanupDeferred, wantCleaned: false, wantBranch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := initLifecycleRepo(t)
			if tc.precreate {
				lifecycleGit(t, root, "branch", "topic")
			}
			path := filepath.Join(t.TempDir(), "checkout")
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var registration string
			result, err := CreateWorktreeOnDisk(ctx, CreateWorktreeOptions{
				ProjectRoot:    root,
				Path:           path,
				Branch:         "topic",
				Mode:           tc.mode,
				FailureCleanup: tc.failureCleanup,
				Runner:         lifecycleTestRunner(t),
				RunGit: func(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
					if len(args) > 1 && args[0] == "worktree" && args[1] == "add" {
						// Simulate a mid-checkout cancellation that leaves Git's
						// initializing lock, checkout directory, and branch behind.
						addArgs := []string{"worktree", "add", "--lock", "--reason", "initializing"}
						if tc.mode == CheckoutNewBranch {
							addArgs = append(addArgs, "-b", "topic", path, "HEAD")
						} else {
							addArgs = append(addArgs, path, "topic")
						}
						lifecycleGit(t, root, addArgs...)
						registration = filepath.Clean(lifecycleGit(t, path, "rev-parse", "--absolute-git-dir"))
						cancel()
						return nil, context.Canceled
					}
					stdout, stderr, runErr := runner.Run(ctx, dir, nil, args...)
					return append(stdout, stderr...), runErr
				},
			})

			require.ErrorIs(t, err, context.Canceled)
			require.NotEmpty(t, registration)
			if !tc.wantCleaned {
				require.NotErrorIs(t, err, ErrWorktreeCleanupIncomplete)
				assert.Equal(t, path, result.Path)
				assert.DirExists(t, path)
				assert.DirExists(t, registration)
				assert.Equal(t, tc.wantBranch, branchExistsInRepo(t, root, "topic"))
				return
			}

			require.NotErrorIs(t, err, ErrWorktreeCleanupIncomplete)
			assert.Empty(t, result.Path)
			assert.Empty(t, result.Branch)
			assert.False(t, result.BranchCreated)
			assert.NoDirExists(t, path)
			assert.NoDirExists(t, registration)
			assert.Equal(t, tc.wantBranch, branchExistsInRepo(t, root, "topic"))

			// Retrying with the same path and branch must succeed immediately.
			retry, retryErr := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
				ProjectRoot: root,
				Path:        path,
				Branch:      "topic",
				Mode:        tc.mode,
				Runner:      lifecycleTestRunner(t),
			})
			require.NoError(t, retryErr)
			assert.Equal(t, path, retry.Path)
			assert.DirExists(t, path)
		})
	}
}

func TestCanceledWorktreeAddReportsIncompleteForUnownedPath(t *testing.T) {
	t.Parallel()
	root := initLifecycleRepo(t)
	path := filepath.Join(t.TempDir(), "checkout")
	userFile := filepath.Join(path, "keep.txt")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	result, err := CreateWorktreeOnDisk(ctx, CreateWorktreeOptions{
		ProjectRoot: root,
		Path:        path,
		Branch:      "topic",
		Runner:      lifecycleTestRunner(t),
		RunGit: func(ctx context.Context, runner gitcmd.Runner, dir string, args ...string) ([]byte, error) {
			if len(args) > 1 && args[0] == "worktree" && args[1] == "add" {
				// Simulate an unowned folder appearing at path without a Git registration.
				require.NoError(t, os.MkdirAll(path, 0o700))
				require.NoError(t, os.WriteFile(userFile, []byte("preserve\n"), 0o600))
				cancel()
				return nil, context.Canceled
			}
			stdout, stderr, runErr := runner.Run(ctx, dir, nil, args...)
			return append(stdout, stderr...), runErr
		},
	})

	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, ErrWorktreeCleanupIncomplete)
	assert.Equal(t, path, result.Path)
	assert.FileExists(t, userFile)
}

func TestSetupHookWithBackgroundProcessDoesNotBlock(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell background helper")
	}
	executable, err := os.Executable()
	require.NoError(t, err)

	for _, tc := range []struct {
		name       string
		cancelHook bool
	}{
		{name: "background child after exit 0", cancelHook: false},
		{name: "grandchild holding stderr after context cancel", cancelHook: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := initLifecycleRepo(t)
			path := filepath.Join(t.TempDir(), "checkout")
			started := make(chan struct{})
			release := make(chan struct{})
			var startedOnce sync.Once
			var helperDone sync.WaitGroup
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				helperDone.Add(1)
				defer helperDone.Done()
				startedOnce.Do(func() { close(started) })
				<-release
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(func() {
				server.Close()
				helperDone.Wait()
			})
			var releaseOnce sync.Once
			releaseHelper := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(releaseHelper)

			script := filepath.Join(root, "bg-hook.sh")
			// Start the helper inheriting stderr without redirecting it.
			body := "#!/bin/sh\n" +
				"KIT_MANAGED_PIPE_HELPER_URL=" + shellquote.Single(server.URL) + " " +
				shellquote.Single(executable) + " -test.run=^TestLifecycleHookHeldPipeHelper$ &\n"
			if tc.cancelHook {
				body += "wait\n"
			}
			require.NoError(t, writeExecutableFixtureFile(script, []byte(body)))

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			runner := lifecycleTestRunner(t)
			done := make(chan error, 1)
			go func() {
				_, createErr := CreateWorktreeOnDisk(ctx, CreateWorktreeOptions{
					ProjectRoot: root,
					Path:        path,
					Branch:      "topic",
					SetupScript: script,
					Runner:      runner,
				})
				done <- createErr
			}()

			select {
			case <-started:
			case <-t.Context().Done():
				require.FailNow(t, "background helper did not start")
			}

			if tc.cancelHook {
				cancel()
				err := <-done
				require.ErrorIs(t, err, context.Canceled)
				assert.NoDirExists(t, path)
				assert.False(t, branchExistsInRepo(t, root, "topic"))
			} else {
				require.NoError(t, <-done)
				assert.DirExists(t, path)
			}
			// Release only after CreateWorktreeOnDisk has already returned,
			// proving WaitDelay broke the inherited stderr pipe wait.
			releaseHelper()
		})
	}
}

func TestLifecycleHookHeldPipeHelper(t *testing.T) {
	url := os.Getenv("KIT_MANAGED_PIPE_HELPER_URL")
	if url == "" {
		return
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, resp.Body)
	require.NoError(t, errors.Join(err, resp.Body.Close()))
}

func TestCreateWorktreeInTrailingSpaceFolders(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("Windows drops spaces at the end of a name")
	}

	t.Run("repository and worktree ending in space", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		seed := initLifecycleRepo(t)
		root := filepath.Join(base, "Site ")
		lifecycleGit(t, base, "clone", seed, root)

		hookOut := filepath.Join(base, "hook-out.txt")
		script := filepath.Join(root, "setup .sh")
		require.NoError(t, writeExecutableFixtureFile(script, []byte("#!/bin/sh\necho ok > "+shellquote.Single(hookOut)+"\n")))

		wtPath := filepath.Join(base, "checkout ")
		result, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
			ProjectRoot: root,
			Path:        wtPath,
			Branch:      "topic",
			Checkout:    CheckoutIsolated,
			SetupScript: script,
			Upstream: UpstreamPolicy{
				Action: UpstreamTrack,
				Scope:  UpstreamWorktree,
				Remote: "origin",
				Ref:    "refs/heads/main",
			},
			Runner: lifecycleTestRunner(t),
		})
		require.NoError(t, err)
		assert.Equal(t, wtPath, result.Path)
		assert.True(t, result.HookRan)
		assert.DirExists(t, wtPath)
		assert.FileExists(t, hookOut)

		remaining, err := result.Rollback(t.Context())
		require.NoError(t, err)
		assert.Empty(t, remaining)
		assert.NoDirExists(t, wtPath)
	})

	t.Run("bare repository ending in space with upstream", func(t *testing.T) {
		t.Parallel()
		base := t.TempDir()
		seed := initLifecycleRepo(t)
		bare := filepath.Join(base, "bare ")
		lifecycleGit(t, base, "clone", "--bare", seed, bare)
		lifecycleGit(t, bare, "config", "remote.origin.fetch", "+refs/heads/*:refs/remotes/origin/*")
		lifecycleGit(t, bare, "fetch", "origin")

		wtPath := filepath.Join(base, "linked ")
		result, err := CreateWorktreeOnDisk(t.Context(), CreateWorktreeOptions{
			ProjectRoot: bare,
			Path:        wtPath,
			Branch:      "topic",
			Upstream: UpstreamPolicy{
				Action: UpstreamTrack,
				Scope:  UpstreamRepository,
				Remote: "origin",
				Ref:    "refs/heads/main",
			},
			Runner: lifecycleTestRunner(t),
		})
		require.NoError(t, err)
		assert.Equal(t, wtPath, result.Path)
		assert.DirExists(t, wtPath)

		remaining, err := result.Rollback(t.Context())
		require.NoError(t, err)
		assert.Empty(t, remaining)
		assert.NoDirExists(t, wtPath)
	})
}
