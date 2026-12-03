package managedworktree

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	gitcmd "go.kenn.io/kit/git/cmd"
	"go.kenn.io/kit/git/internal/shellquote"
)

// RestoreTrustedCheckoutOptions selects an isolated worktree whose tree the
// caller now trusts.
type RestoreTrustedCheckoutOptions struct {
	// Path is the isolated worktree.
	Path   string
	Runner gitcmd.Runner
	RunGit GitRunner
}

// RestoreTrustedCheckout removes the isolation that CheckoutIsolated persisted
// in a worktree's configuration, so later Git commands there run the
// repository's hooks, filters, diff and merge drivers, and fsmonitor again.
//
// Call it only after the user has reviewed the checked-out tree, for example
// through an explicit open or approve action. It removes only worktree-scoped
// entries whose values match what isolation writes. A worktree-scoped entry
// the user set to the same value, such as core.fsmonitor=false, is removed
// too. Worktrees without worktree configuration are left unchanged.
func RestoreTrustedCheckout(ctx context.Context, opts RestoreTrustedCheckoutOptions) error {
	ctx = withLifecycleExecution(ctx, opts.Runner, opts.RunGit, nil)
	path, err := absRequired(opts.Path, "worktree path")
	if err != nil {
		return err
	}
	enabled, err := runLifecycleGit(ctx, path,
		"config", "--type=bool", "--get", "extensions.worktreeConfig")
	if gitcmd.IsExitCode(err, 1) || err == nil && strings.TrimSpace(string(enabled)) != "true" {
		// Without the extension --worktree would address shared config.
		return nil
	}
	if err != nil {
		return fmt.Errorf(
			"inspect worktree configuration support: %w: %s",
			err, strings.TrimSpace(string(enabled)),
		)
	}
	hooksPath, err := isolationHooksPath(ctx, path)
	if err != nil {
		return err
	}
	out, err := runLifecycleGit(ctx, path, "config", "--worktree", "--null", "--list")
	if err != nil {
		return fmt.Errorf(
			"inspect worktree configuration: %w: %s",
			err, strings.TrimSpace(string(out)),
		)
	}
	// Unset a key only when every worktree-scoped value is one isolation wrote.
	isolated := map[string]bool{}
	var keys []string
	for field := range bytes.SplitSeq(out, []byte{0}) {
		if len(field) == 0 {
			continue
		}
		key, value, _ := strings.Cut(string(field), "\n")
		matches := isolationConfigEntry(key, value, hooksPath)
		previous, seen := isolated[key]
		if !seen {
			keys = append(keys, key)
			previous = true
		}
		isolated[key] = previous && matches
	}
	for _, key := range keys {
		if !isolated[key] {
			continue
		}
		if out, err := runLifecycleGit(ctx, path,
			"config", "--worktree", "--unset-all", key); err != nil {
			return fmt.Errorf(
				"remove untrusted-tree isolation for %s: %w: %s",
				key, err, strings.TrimSpace(string(out)),
			)
		}
	}
	return nil
}

// isolationHooksPath returns the empty hooks directory managedEmptyHooksPath
// creates, without creating it.
func isolationHooksPath(ctx context.Context, path string) (string, error) {
	out, err := runLifecycleGitWithRunner(
		ctx, lifecycleRunner(ctx).WithConfig("core.hooksPath", os.DevNull),
		path, "rev-parse", "--git-common-dir",
	)
	if err != nil {
		return "", fmt.Errorf(
			"resolve common Git directory: %w: %s",
			err, strings.TrimSpace(string(out)),
		)
	}
	commonDir := strings.TrimSpace(string(out))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(path, commonDir)
	}
	return filepath.Join(commonDir, "kit-managed", "empty-hooks"), nil
}

// isolationConfigEntry reports whether key=value is one of the entries
// prepareUntrustedTreeIsolation and completeUntrustedTreeIsolation persist.
// Git lists keys with lowercase section and variable names.
func isolationConfigEntry(key, value, hooksPath string) bool {
	switch key {
	case "core.hookspath":
		return sameHooksPath(value, hooksPath)
	case "core.fsmonitor", "submodule.recurse", "fetch.recursesubmodules":
		return value == "false"
	}
	section, rest, _ := strings.Cut(key, ".")
	dot := strings.LastIndexByte(rest, '.')
	if dot <= 0 {
		return false
	}
	variable := rest[dot+1:]
	switch section + "." + variable {
	case "hook.enabled", "submodule.fetchrecursesubmodules":
		return value == "false"
	case "filter.clean", "filter.smudge", "filter.process":
		return value == ""
	case "filter.required":
		return value == "false"
	case "diff.command":
		return value == safeExternalDiffCommand
	case "diff.textconv":
		return value == safeTextconvCommand
	case "merge.driver":
		return isSafeMergeDriverCommand(value, hooksPath)
	}
	return false
}

func sameHooksPath(value, hooksPath string) bool {
	if filepath.Clean(value) == filepath.Clean(hooksPath) {
		return true
	}
	valueInfo, err := os.Stat(value)
	if err != nil {
		return false
	}
	hooksInfo, err := os.Stat(hooksPath)
	return err == nil && os.SameFile(valueInfo, hooksInfo)
}

// isSafeMergeDriverCommand matches safeMergeDriverCommand output for this
// repository's classifier directory, whatever Git path it pinned.
func isSafeMergeDriverCommand(value, hooksPath string) bool {
	classifier := hooksPath
	if filepath.Separator == '\\' {
		classifier = filepath.ToSlash(classifier)
	}
	classifier = shellquote.Single(strings.ReplaceAll(classifier, "%", "%%"))
	return strings.HasPrefix(value, "f() { [ -x ") &&
		strings.Contains(value, " -C "+classifier+" ") &&
		strings.HasSuffix(value, `f %L "%A" "%O" "%B"`)
}
