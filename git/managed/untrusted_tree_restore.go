package managedworktree

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path"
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
	worktree, err := absRequired(opts.Path, "worktree path")
	if err != nil {
		return err
	}
	enabled, err := runLifecycleGit(ctx, worktree,
		"config", "--local", "--type=bool", "--get", "extensions.worktreeConfig")
	if gitcmd.IsExitCode(err, 1) || err == nil && strings.TrimSpace(string(enabled)) != "true" {
		// Git honors the extension only in repository config. Without it,
		// --worktree would address shared config.
		return nil
	}
	if err != nil {
		return fmt.Errorf(
			"inspect worktree configuration support: %w: %s",
			err, strings.TrimSpace(string(enabled)),
		)
	}
	hooksPath, err := isolationHooksPath(ctx, worktree)
	if err != nil {
		return err
	}
	out, err := runLifecycleGit(ctx, worktree, "config", "--worktree", "--null", "--list")
	if err != nil {
		return fmt.Errorf(
			"inspect worktree configuration: %w: %s",
			err, strings.TrimSpace(string(out)),
		)
	}
	type entry struct{ key, value string }
	var entries []entry
	for field := range bytes.SplitSeq(out, []byte{0}) {
		if len(field) == 0 {
			continue
		}
		key, value, _ := strings.Cut(string(field), "\n")
		entries = append(entries, entry{key, value})
	}
	// The merge-driver classifier directory is the hooks path as spelled at
	// creation, which can be a symlink alias of the one resolved here.
	classifierDirs := []string{hooksPath}
	for _, e := range entries {
		if strings.HasPrefix(e.key, "merge.") && strings.HasSuffix(e.key, ".driver") {
			if dir, ok := mergeDriverClassifierDir(e.value); ok && sameHooksPath(dir, hooksPath) {
				classifierDirs = append(classifierDirs, dir)
			}
		}
	}
	// Unset a key only when every worktree-scoped value is one isolation wrote.
	isolated := map[string]bool{}
	var keys []string
	for _, e := range entries {
		key := e.key
		matches := isolationConfigEntry(key, e.value, hooksPath, classifierDirs)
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
		if out, err := runLifecycleGit(ctx, worktree,
			"config", "--worktree", "--unset-all", key); err != nil {
			return fmt.Errorf(
				"remove untrusted-tree isolation for %s: %w: %s",
				key, err, strings.TrimSpace(string(out)),
			)
		}
	}
	return nil
}

// worktreeIsIsolated reports whether worktree has persisted untrusted-tree
// isolation active in its worktree-scoped Git configuration.
func worktreeIsIsolated(ctx context.Context, worktree string) (bool, error) {
	enabled, err := runLifecycleGit(ctx, worktree,
		"config", "--local", "--type=bool", "--get", "extensions.worktreeConfig")
	if gitcmd.IsExitCode(err, 1) || (err == nil && strings.TrimSpace(string(enabled)) != "true") {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf(
			"inspect worktree configuration support: %w: %s",
			err, strings.TrimSpace(string(enabled)),
		)
	}
	hooksPath, err := isolationHooksPath(ctx, worktree)
	if err != nil {
		return false, err
	}
	out, err := runLifecycleGit(ctx, worktree, "config", "--worktree", "--get", "core.hooksPath")
	if gitcmd.IsExitCode(err, 1) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf(
			"inspect worktree isolation hooks path: %w: %s",
			err, strings.TrimSpace(string(out)),
		)
	}
	return sameHooksPath(strings.TrimRight(string(out), "\r\n"), hooksPath), nil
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
	commonDir := strings.TrimRight(string(out), "\r\n")
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(path, commonDir)
	}
	return filepath.Join(commonDir, "kit-managed", "empty-hooks"), nil
}

// isolationConfigEntry reports whether key=value is one of the entries
// prepareUntrustedTreeIsolation and completeUntrustedTreeIsolation persist.
// Git lists keys with lowercase section and variable names.
func isolationConfigEntry(key, value, hooksPath string, classifierDirs []string) bool {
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
		return isSafeMergeDriverCommand(value, classifierDirs)
	}
	return false
}

func sameHooksPath(value, hooksPath string) bool {
	// Isolation writes an absolute path. A relative value is a user edit, and
	// Stat would resolve it against this process's directory.
	if !filepath.IsAbs(value) {
		return false
	}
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

// isSafeMergeDriverCommand reports whether value is exactly the
// safeMergeDriverCommand output for one of the classifier directories. Only
// the pinned Git path may differ, because Git may have moved since creation.
func isSafeMergeDriverCommand(value string, classifierDirs []string) bool {
	const prefix, end = "f() { [ -x ", " ] || return 129; "
	rest, ok := strings.CutPrefix(value, prefix)
	if !ok {
		return false
	}
	quotedGit, _, ok := strings.Cut(rest, end)
	if !ok || !canonicalQuotedPath(quotedGit) {
		return false
	}
	const placeholder = "/kit-git-placeholder"
	quotedPlaceholder := shellquote.Single(placeholder)
	for _, dir := range classifierDirs {
		expected := safeMergeDriverCommand(placeholder, dir)
		if strings.ReplaceAll(expected, quotedPlaceholder, quotedGit) == value {
			return true
		}
	}
	return false
}

// mergeDriverClassifierDir returns the classifier directory embedded in a
// safeMergeDriverCommand-shaped value. isSafeMergeDriverCommand still checks
// the whole command.
func mergeDriverClassifierDir(value string) (string, bool) {
	_, rest, ok := strings.Cut(value, " -C ")
	if !ok {
		return "", false
	}
	quoted, _, ok := strings.Cut(rest, " diff --no-index ")
	if !ok || !canonicalQuotedPath(quoted) {
		return "", false
	}
	dir := strings.ReplaceAll(quoted[1:len(quoted)-1], `'\''`, "'")
	return strings.ReplaceAll(dir, "%%", "%"), true
}

// canonicalQuotedPath reports whether quoted is exactly shellquote.Single of
// an absolute path, so a shell expression in its place counts as an edit.
func canonicalQuotedPath(quoted string) bool {
	if len(quoted) < 2 || quoted[0] != '\'' || quoted[len(quoted)-1] != '\'' {
		return false
	}
	unquoted := strings.ReplaceAll(quoted[1:len(quoted)-1], `'\''`, "'")
	return shellquote.Single(unquoted) == quoted &&
		(path.IsAbs(unquoted) || filepath.IsAbs(filepath.FromSlash(unquoted)))
}
