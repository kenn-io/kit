// Package gitworktree creates isolated git worktrees and captures patches.
//
// Temporary worktrees are created detached, with hooks disabled during
// creation, and cleaned up on partial failures. Submodule initialization keeps
// file:// protocol allowances limited to the top-level .gitmodules owned by
// the repository under test, avoiding recursive trust of nested .gitmodules.
package gitworktree

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	gitcmd "go.kenn.io/kit/git/cmd"
	gitenv "go.kenn.io/kit/git/env"
)

// Worktree is a temporary linked worktree. Call Close when finished.
type Worktree struct {
	// Dir is the linked worktree directory.
	Dir string
	// Repo is the parent repository used for git worktree removal.
	Repo string
	// BaseSHA is the commit checked out at creation, supplied by the caller
	// or resolved from the worktree HEAD.
	BaseSHA string
	runner  gitcmd.Runner
}

// Options configures Create.
type Options struct {
	// ParentDir is passed to os.MkdirTemp for the worktree directory.
	ParentDir string
	// Prefix is passed to os.MkdirTemp. A package default is used when empty.
	Prefix string
	// InitSubmodules initializes submodules after worktree creation.
	// Create skips initialization when the checkout has no .gitmodules or gitlinks.
	InitSubmodules bool
	// PullLFS runs git lfs pull when git-lfs is installed for the checkout.
	// Create skips the pull when no tracked files have the filter=lfs attribute.
	PullLFS bool
	// BaseSHA is the full commit ID the caller already resolved ref to. When set,
	// Create checks out this commit instead of ref and skips resolving HEAD.
	BaseSHA string
	// Runner overrides the git runner. When zero, gitcmd.New is used.
	Runner gitcmd.Runner
}

// Create creates a detached worktree at ref, or Options.BaseSHA when set.
// Hooks are disabled for worktree add so user hooks do not run in internal
// automation checkouts.
func Create(ctx context.Context, repoPath, ref string, opts Options) (_ *Worktree, err error) {
	if ref == "" {
		return nil, errors.New("ref must not be empty")
	}
	if opts.BaseSHA != "" {
		ref = opts.BaseSHA
	}
	runner := opts.Runner
	if runner.Env == nil {
		runner = gitcmd.New()
	}
	prefix := opts.Prefix
	if prefix == "" {
		prefix = "kit-worktree-"
	}
	worktreeDir, err := os.MkdirTemp(opts.ParentDir, prefix)
	if err != nil {
		return nil, err
	}
	wt := &Worktree{Dir: worktreeDir, Repo: repoPath, runner: runner}
	defer func() {
		if err != nil {
			// Interrupted adds can leave Git's initializing lock. Force twice to remove it.
			_, _, _ = runner.Run(context.WithoutCancel(ctx), repoPath, nil, "worktree", "remove", "--force", "--force", "--", worktreeDir)
			_ = os.RemoveAll(worktreeDir)
		}
	}()

	addRunner := runner.WithConfig("core.hooksPath", os.DevNull)
	if _, _, err := addRunner.Run(ctx, repoPath, nil, "worktree", "add", "--detach", "--", worktreeDir, ref); err != nil {
		_ = os.RemoveAll(worktreeDir)
		return nil, fmt.Errorf("git worktree add: %w", err)
	}
	if opts.InitSubmodules && wt.hasSubmodules(ctx) {
		if err := wt.InitSubmodules(ctx); err != nil {
			return nil, err
		}
	}
	if opts.PullLFS && wt.hasLFSFiles(ctx) {
		wt.PullLFS(ctx)
	}
	wt.BaseSHA = opts.BaseSHA
	if wt.BaseSHA == "" {
		wt.BaseSHA = wt.ResolveBaseSHA(ctx)
	}
	return wt, nil
}

func (w *Worktree) hasSubmodules(ctx context.Context) bool {
	if _, err := os.Lstat(filepath.Join(w.Dir, ".gitmodules")); !errors.Is(err, os.ErrNotExist) {
		return true
	}
	out, err := w.runner.Output(ctx, w.Dir, "ls-files", "-z", "--format=%(objectmode)")
	if err != nil {
		return true
	}
	for mode := range strings.SplitSeq(string(out), "\x00") {
		if mode == "160000" {
			return true
		}
	}
	return false
}

func (w *Worktree) hasLFSFiles(ctx context.Context) bool {
	out, err := w.runner.Output(ctx, w.Dir, "ls-files", "-z", "--", ":(attr:filter=lfs)")
	return err != nil || len(out) > 0
}

// Close removes the linked worktree and its directory.
func (w *Worktree) Close(ctx context.Context) error {
	return w.cleanup(ctx)
}

func (w *Worktree) cleanup(ctx context.Context) error {
	_, _, gitErr := w.runner.Run(ctx, w.Repo, nil, "worktree", "remove", "--force", "--", w.Dir)
	rmErr := os.RemoveAll(w.Dir)
	if gitErr != nil {
		return gitErr
	}
	return rmErr
}

// ResolveBaseSHA resolves the worktree HEAD. It returns "" on failure.
func (w *Worktree) ResolveBaseSHA(ctx context.Context) string {
	out, err := w.runner.Output(ctx, w.Dir, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// PullLFS runs git lfs pull when git-lfs is available for the checkout.
func (w *Worktree) PullLFS(ctx context.Context) {
	if _, _, err := w.runner.Run(ctx, w.Dir, nil, "lfs", "env"); err == nil {
		_, _, _ = w.runner.Run(ctx, w.Dir, nil, "lfs", "pull")
	}
}

// InitSubmodules initializes submodules while limiting file:// protocol
// exposure. File protocol is enabled only for the top-level pass when the
// repository-owned .gitmodules requires it; recursive nested .gitmodules stay
// subject to git's default protocol policy.
func (w *Worktree) InitSubmodules(ctx context.Context) error {
	allowFileProtocol, err := UsesFileProtocolSubmodules(w.Dir)
	if err != nil {
		return fmt.Errorf("detect submodule protocol requirements: %w", err)
	}
	if err := w.submoduleUpdate(ctx, allowFileProtocol); err != nil {
		return err
	}
	paths, err := ListSubmodulePaths(ctx, w.runner, w.Dir)
	if err != nil || len(paths) == 0 {
		return err
	}
	for _, subPath := range paths {
		if !filepath.IsLocal(subPath) {
			return fmt.Errorf("submodule path %q escapes worktree", subPath)
		}
		subDir := filepath.Join(w.Dir, subPath)
		if _, err := os.Lstat(filepath.Join(subDir, ".git")); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("inspect submodule %q: %w", subPath, err)
		}
		// Run it here and not in the submodule: basic auth goes to the servers in
		// this repository's configuration, and a submodule's own remote comes from
		// a tracked .gitmodules file.
		err := w.submoduleUpdate(ctx, false, "--recursive", "--", ":(literal)"+filepath.ToSlash(subPath))
		if err != nil && !IsFileProtocolError(err) {
			return err
		}
	}
	return nil
}

func (w *Worktree) submoduleUpdate(ctx context.Context, allowFileProtocol bool, extraArgs ...string) error {
	runner := diagnosticRunner(w.runner)
	if allowFileProtocol {
		runner = runner.WithConfig("protocol.file.allow", "always")
	}
	args := append([]string{"submodule", "update", "--init"}, extraArgs...)
	if _, _, err := runner.Run(ctx, w.Dir, nil, args...); err != nil {
		return fmt.Errorf("git submodule update: %w", err)
	}
	return nil
}

// ListSubmodulePaths returns registered gitlink paths from the repository index
// without shell expansion.
func ListSubmodulePaths(ctx context.Context, runner gitcmd.Runner, repoPath string) ([]string, error) {
	if runner.Env == nil {
		runner = gitcmd.New()
	}
	out, err := runner.Output(ctx, repoPath, "ls-files", "-z", "--stage")
	if err != nil {
		return nil, fmt.Errorf("git ls-files: %w", err)
	}
	var paths []string
	for entry := range bytes.SplitSeq(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, pathBytes, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok || len(pathBytes) == 0 {
			continue
		}
		mode, _, ok := bytes.Cut(meta, []byte{' '})
		if !ok || string(mode) != "160000" {
			continue
		}
		paths = append(paths, string(pathBytes))
	}
	return paths, nil
}

// IsFileProtocolError reports git's file transport denial.
func IsFileProtocolError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "transport 'file' not allowed") //nolint:kennlint // errtext: git stderr text is the only signal for this denial
}

// CapturePatch stages all changes, including those outside a sparse checkout,
// and returns a binary patch against BaseSHA. It fails when a submodule has
// uncommitted changes, because a patch of this repository cannot hold them.
func (w *Worktree) CapturePatch(ctx context.Context) (string, error) {
	if _, _, err := w.runner.Run(ctx, w.Dir, nil, "add", "-A", "--sparse"); err != nil {
		return "", fmt.Errorf("git add in worktree: %w", err)
	}
	// Only a staged submodule without a conflict reports its uncommitted files.
	if err := w.checkSubmodulesClean(ctx); err != nil {
		return "", err
	}
	if w.BaseSHA != "" {
		treeOut, err := w.runner.Output(ctx, w.Dir, "write-tree")
		if err == nil {
			tree := strings.TrimSpace(string(treeOut))
			diff, err := w.runner.Output(ctx, w.Dir, "diff-tree", "-p", "--binary", w.BaseSHA, tree)
			if err == nil && len(diff) > 0 {
				return string(diff), nil
			}
		}
	}
	diff, err := w.runner.Output(ctx, w.Dir, "diff", "--cached", "--binary")
	if err != nil {
		return "", fmt.Errorf("git diff in worktree: %w", err)
	}
	return string(diff), nil
}

// checkSubmodulesClean returns an error naming submodules with modified or
// untracked files.
func (w *Worktree) checkSubmodulesClean(ctx context.Context) error {
	// A submodule's own configuration can hide its untracked files.
	runner := w.runner.WithConfig("status.showUntrackedFiles", "normal")
	out, err := runner.Output(ctx, w.Dir,
		"status", "--porcelain=v2", "-z", "--no-renames", "--ignore-submodules=none")
	if err != nil {
		return fmt.Errorf("git status in worktree: %w", err)
	}
	var dirty []string
	for entry := range strings.SplitSeq(string(out), "\x00") {
		// 1 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <path>, where <sub> is
		// S<commit><modified><untracked> for a submodule.
		fields := strings.SplitN(entry, " ", 9)
		if len(fields) == 9 && fields[0] == "1" && strings.HasPrefix(fields[2], "S") &&
			strings.ContainsAny(fields[2], "MU") {
			dirty = append(dirty, strconv.Quote(fields[8]))
		}
	}
	if len(dirty) > 0 {
		return fmt.Errorf("uncommitted changes in submodule %s cannot be captured in a patch", strings.Join(dirty, ", "))
	}
	return nil
}

// ApplyPatch applies a binary patch to the working tree containing repoPath.
// Patch paths are relative to the top of that working tree.
//
// Like git apply, it refuses a rename that changes only letter case on a
// filesystem that ignores case.
func ApplyPatch(ctx context.Context, repoPath, patch string) error {
	return applyPatch(ctx, repoPath, patch, false)
}

// CheckPatch dry-runs patch application.
func CheckPatch(ctx context.Context, repoPath, patch string) error {
	return applyPatch(ctx, repoPath, patch, true)
}

// PatchConflictError indicates a patch does not apply cleanly.
type PatchConflictError struct {
	Detail string
}

func (e *PatchConflictError) Error() string {
	return "patch conflict: " + e.Detail
}

func applyPatch(ctx context.Context, repoPath, patch string, checkOnly bool) error {
	if patch == "" {
		return nil
	}
	runner := diagnosticRunner(gitcmd.New())
	// git apply skips files outside its working directory without an error.
	out, err := runner.Output(ctx, repoPath, "rev-parse", "--show-toplevel")
	if err != nil {
		return fmt.Errorf("find repository root: %w", err)
	}
	root := strings.TrimRight(string(out), "\r\n")
	runner, err = withCheckoutLineEndings(ctx, runner, root)
	if err != nil {
		return err
	}
	// Repository whitespace settings must not rewrite captured content.
	args := []string{"apply", "--whitespace=nowarn"}
	if checkOnly {
		args = append(args, "--check")
	}
	args = append(args, "--binary", "-")
	_, stderr, err := runner.Run(ctx, root, strings.NewReader(patch), args...)
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(string(stderr))
	if checkOnly && isPatchConflict(msg) {
		return &PatchConflictError{Detail: msg}
	}
	if msg == "" {
		return err
	}
	if checkOnly {
		return fmt.Errorf("patch check failed: %s", msg)
	}
	return fmt.Errorf("git apply: %w", err)
}

// diagnosticRunner makes git print the English messages this package matches.
func diagnosticRunner(runner gitcmd.Runner) gitcmd.Runner {
	env := runner.Env
	if env == nil {
		env = os.Environ()
	}
	return runner.WithEnv(slices.Concat(env, []string{"LC_ALL=C"}))
}

// withCheckoutLineEndings forwards the line-ending settings from the user's
// global and system git config, which runner hides. Git for Windows sets
// core.autocrlf there, and git apply needs it to match a CRLF checkout.
func withCheckoutLineEndings(ctx context.Context, runner gitcmd.Runner, root string) (gitcmd.Runner, error) {
	user := runner
	user.NullGlobalConfig = false
	user.NoSystemConfig = false
	// Keep only the variables that choose the config files. The others could
	// point git at another repository.
	user.StripEnv = false
	user.Env = gitenv.StripAll(runner.Env)
	for _, entry := range runner.Env {
		switch key, _, _ := strings.Cut(entry, "="); strings.ToUpper(key) { // Windows ignores case.
		case "GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM":
			user.Env = append(user.Env, entry)
		}
	}
	for _, key := range []string{"core.autocrlf", "core.eol"} {
		// A key without a value means true.
		out, err := user.Output(ctx, root, "config", "--type=bool-or-str", "--get", key)
		if gitcmd.IsExitCode(err, 1) {
			continue
		}
		if err != nil {
			return runner, fmt.Errorf("read %s: %w", key, err)
		}
		runner = runner.WithConfig(key, strings.TrimSpace(string(out)))
	}
	return runner, nil
}

func isPatchConflict(msg string) bool {
	return strings.Contains(msg, "patch failed") || strings.Contains(msg, "does not apply")
}

// UsesFileProtocolSubmodules scans .gitmodules files for local/file URLs.
func UsesFileProtocolSubmodules(repoPath string) (bool, error) {
	paths, err := findGitmodulesPaths(repoPath)
	if err != nil {
		return false, err
	}
	topLevel := filepath.Join(repoPath, ".gitmodules")
	for _, path := range paths {
		usesFile, err := gitmodulesUsesFileProtocol(path)
		if err != nil {
			if path == topLevel {
				return false, err
			}
			continue
		}
		if usesFile {
			return true, nil
		}
	}
	return false, nil
}

func gitmodulesUsesFileProtocol(path string) (bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		url, ok := ParseGitmodulesURL(scanner.Text())
		if ok && IsFileProtocolURL(url) {
			return true, nil
		}
	}
	return false, scanner.Err()
}

// ParseGitmodulesURL parses a url = value line from .gitmodules.
func ParseGitmodulesURL(line string) (string, bool) {
	line = strings.TrimSpace(line)
	if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
		return "", false
	}
	parts := strings.SplitN(line, "=", 2)
	if len(parts) != 2 || !strings.EqualFold(strings.TrimSpace(parts[0]), "url") {
		return "", false
	}
	url := strings.TrimSpace(parts[1])
	if unquoted, err := strconv.Unquote(url); err == nil {
		url = unquoted
	}
	return url, true
}

func findGitmodulesPaths(repoPath string) ([]string, error) {
	var paths []string
	err := filepath.WalkDir(repoPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if path == repoPath {
				return err
			}
			return nil
		}
		if d.IsDir() && d.Name() == ".git" {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() == ".gitmodules" {
			paths = append(paths, path)
		}
		return nil
	})
	return paths, err
}

// IsFileProtocolURL reports whether url names a local filesystem transport.
func IsFileProtocolURL(url string) bool {
	lower := strings.ToLower(url)
	if strings.HasPrefix(lower, "file:") {
		return true
	}
	if strings.HasPrefix(url, "/") || strings.HasPrefix(url, "./") || strings.HasPrefix(url, "../") {
		return true
	}
	if len(url) >= 2 && isAlpha(url[0]) && url[1] == ':' {
		return true
	}
	return strings.HasPrefix(url, `\\`)
}

func isAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
