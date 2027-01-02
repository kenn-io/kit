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
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	gitcmd "go.kenn.io/kit/git/cmd"
	gitenv "go.kenn.io/kit/git/env"
	"go.kenn.io/kit/internal/removetree"
	"go.kenn.io/kit/pathresolve"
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
	// Create skips the pull when no tracked files have the filter=lfs attribute,
	// and fails when the pull does.
	PullLFS bool
	// BaseSHA is the full commit ID the caller already resolved ref to. When set,
	// Create checks out this commit instead of ref and skips resolving HEAD.
	BaseSHA string
	// Runner overrides the git runner. When zero, gitcmd.New is used.
	Runner gitcmd.Runner
}

// Create creates a detached worktree at ref, or Options.BaseSHA when set.
// No hooks run while it creates the worktree, so user hooks do not run in
// internal automation checkouts.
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
	parentDir := opts.ParentDir
	if parentDir != "" {
		// Resolve symlinks before filepath.Abs so link/.. traverses the real target.
		resolved, evalErr := pathresolve.EvalSymlinks(parentDir)
		if evalErr != nil {
			return nil, fmt.Errorf("resolve worktree parent dir: %w", evalErr)
		}
		parentDir, err = filepath.Abs(resolved)
		if err != nil {
			return nil, fmt.Errorf("resolve worktree parent dir: %w", err)
		}
	}
	worktreeDir, err := os.MkdirTemp(parentDir, prefix)
	if err != nil {
		return nil, err
	}
	if resolved, evalErr := pathresolve.EvalSymlinks(worktreeDir); evalErr == nil {
		worktreeDir = resolved
	}
	worktreeDir, err = filepath.Abs(worktreeDir)
	if err != nil {
		_ = os.RemoveAll(worktreeDir)
		return nil, fmt.Errorf("resolve worktree dir: %w", err)
	}
	wt := &Worktree{Dir: worktreeDir, Repo: repoPath, runner: runner}
	defer func() {
		if err != nil {
			// Interrupted adds can leave Git's initializing lock. Force twice to remove it.
			_, _, _ = runner.Run(context.WithoutCancel(ctx), repoPath, nil, "worktree", "remove", "--force", "--force", "--", worktreeDir)
			_ = os.RemoveAll(worktreeDir)
		}
	}()

	wt.runner, err = withoutHooks(ctx, runner, repoPath)
	if err != nil {
		return nil, err
	}
	if _, _, err := wt.runner.Run(ctx, repoPath, nil, "worktree", "add", "--detach", "--", worktreeDir, ref); err != nil {
		_ = os.RemoveAll(worktreeDir)
		return nil, fmt.Errorf("git worktree add: %w", err)
	}
	if opts.InitSubmodules && wt.hasSubmodules(ctx) {
		if err := wt.InitSubmodules(ctx); err != nil {
			return nil, err
		}
	}
	if opts.PullLFS && wt.hasLFSFiles(ctx) {
		if err := wt.PullLFS(ctx); err != nil {
			return nil, err
		}
	}
	wt.BaseSHA = opts.BaseSHA
	if wt.BaseSHA == "" {
		wt.BaseSHA = wt.ResolveBaseSHA(ctx)
	}
	wt.runner = runner
	return wt, nil
}

// withoutHooks turns off hook files, and the hooks that the configuration
// defines by name.
func withoutHooks(ctx context.Context, runner gitcmd.Runner, repoPath string) (gitcmd.Runner, error) {
	runner = runner.WithConfig("core.hooksPath", os.DevNull)
	// A conditional include can define hooks for the new worktree only, which the
	// list below does not show. Git 2.54 has just the switch for each name.
	for _, event := range []string{"post-checkout", "post-index-change", "reference-transaction"} {
		runner = runner.WithConfig("hook."+event+".enabled", "false")
	}
	out, err := runner.Output(ctx, repoPath, "config", "--null", "--name-only", "--get-regexp", `^hook\..*\.`)
	if err != nil && !gitcmd.IsExitCode(err, 1) {
		return runner, fmt.Errorf("list configured hooks: %w", err)
	}
	for key := range strings.SplitSeq(string(out), "\x00") {
		if name, ok := strings.CutPrefix(key, "hook."); ok {
			runner = runner.WithConfig("hook."+name[:strings.LastIndex(name, ".")]+".enabled", "false")
		}
	}
	return runner, nil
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
	// Git drops the registration even when it cannot delete a read-only folder.
	_ = removetree.MakeWritable(w.Dir)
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

// PullLFS runs git lfs pull. It does nothing when git-lfs is not available, so
// the checkout then keeps LFS pointer files.
func (w *Worktree) PullLFS(ctx context.Context) error {
	if _, _, err := w.runner.Run(ctx, w.Dir, nil, "lfs", "version"); err != nil {
		return ctx.Err()
	}
	_, _, err := w.runner.Run(ctx, w.Dir, nil, "lfs", "pull")
	return err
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
// without shell expansion, relative to the repository root even when repoPath
// is a subdirectory.
func ListSubmodulePaths(ctx context.Context, runner gitcmd.Runner, repoPath string) ([]string, error) {
	if runner.Env == nil {
		runner = gitcmd.New()
	}
	out, err := runner.Output(ctx, repoPath, "ls-files", "-z", "--stage", "--full-name", "--", ":/")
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

// EmbeddedRepoError indicates that CapturePatch found one or more embedded git
// repositories or new gitlinks that are not registered in .gitmodules.
//
// Removing the nested .git directory turns an untracked embedded repository into
// ordinary files. If the path was already staged as a gitlink, callers must also
// remove the staged index entry (for example with `git rm -f --cached <path>`)
// before retrying CapturePatch.
type EmbeddedRepoError struct {
	// Paths are the repository-relative slash-separated paths of the
	// unregistered embedded repositories or gitlinks, sorted lexicographically.
	Paths []string
}

func (e *EmbeddedRepoError) Error() string {
	if len(e.Paths) == 0 {
		return "embedded git repository not in .gitmodules"
	}
	if len(e.Paths) == 1 {
		return "embedded git repository not in .gitmodules: " + strconv.Quote(e.Paths[0])
	}
	return "embedded git repositories not in .gitmodules: " + formatQuotedPaths(e.Paths)
}

func formatQuotedPaths(paths []string) string {
	quoted := make([]string, len(paths))
	for i, p := range paths {
		quoted[i] = strconv.Quote(p)
	}
	return strings.Join(quoted, ", ")
}

// CapturePatch stages all changes, including those outside a sparse checkout,
// and returns a binary patch against BaseSHA, or against HEAD when BaseSHA is
// empty.
//
// It returns *EmbeddedRepoError when the worktree introduces an embedded git
// repository or new gitlink (mode 160000) that is not registered in .gitmodules.
// It also fails when a submodule has uncommitted changes, or points to a commit
// that none of its remote-tracking branches contains, because a patch of this
// repository cannot hold them. A new commit of a submodule that is not checked
// out cannot be checked, so it fails too.
//
// Files that the user's own core.excludesFile ignores stay out, as in git status.
// Untracked macOS AppleDouble metadata files (._*) are also left out so patches
// captured on ExFAT/FAT volumes apply cleanly.
// Other user and system configuration, such as filters, does not apply.
func (w *Worktree) CapturePatch(ctx context.Context) (string, error) {
	original := w
	runner, err := forwardUserConfig(ctx, w.runner, w.Dir, "path", "core.excludesFile")
	if err != nil {
		return "", err
	}
	w = &Worktree{Dir: w.Dir, Repo: w.Repo, BaseSHA: w.BaseSHA, runner: runner}
	if err := w.checkUntrackedEmbeddedRepos(ctx); err != nil {
		return "", err
	}
	appleDouble, err := w.untrackedAppleDoubleFiles(ctx)
	if err != nil {
		return "", err
	}
	if len(appleDouble) == 0 {
		if _, _, err := w.runner.Run(ctx, w.Dir, nil, "add", "-A", "--sparse"); err != nil {
			return "", fmt.Errorf("git add in worktree: %w", err)
		}
	} else {
		// Stage tracked modifications and deletions first, then stage untracked
		// files while excluding only verified AppleDouble metadata files.
		if _, _, err := w.runner.Run(ctx, w.Dir, nil, "add", "-u", "--sparse"); err != nil {
			return "", fmt.Errorf("git add in worktree: %w", err)
		}
		var pathspecs bytes.Buffer
		pathspecs.WriteString(".\x00")
		for _, path := range appleDouble {
			pathspecs.WriteString(":(literal,exclude)")
			pathspecs.WriteString(path)
			pathspecs.WriteByte(0)
		}
		if _, _, err := w.runner.Run(ctx, w.Dir, &pathspecs, "add", "-A", "--sparse", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return "", fmt.Errorf("git add in worktree: %w", err)
		}
	}
	raw, err := w.diffStaged(ctx, "--raw", "-z", "--no-renames")
	if err != nil {
		return "", err
	}
	gitlinks := parseGitlinks(raw)
	if err := w.checkNewGitlinks(ctx, gitlinks); err != nil {
		return "", err
	}
	// Only a staged submodule without a conflict reports its uncommitted files.
	// The forwarded setting would replace a submodule's own ignore file here.
	if err := original.checkSubmodulesClean(ctx); err != nil {
		return "", err
	}
	if err := w.checkSubmoduleCommits(ctx, gitlinks); err != nil {
		return "", err
	}
	diff, err := w.diffStaged(ctx, "-p", "--binary")
	return string(diff), err
}

// untrackedAppleDoubleFiles returns repo-relative paths of untracked ._*
// regular files whose header matches the RFC 1740 AppleDouble magic number
// (0x00051607). Ordinary user files named ._* (for example from a rename) are
// left alone so they are still captured in patches.
func (w *Worktree) untrackedAppleDoubleFiles(ctx context.Context) ([]string, error) {
	out, err := w.runner.Output(ctx, w.Dir, "status", "--porcelain=v1", "-z", "-uall", "--ignore-submodules=all", "--", ":(glob)._*", ":(glob)**/._*")
	if err != nil {
		return nil, fmt.Errorf("git status in worktree: %w", err)
	}
	var excluded []string
	entries := bytes.Split(out, []byte{0})
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if len(entry) < 4 || entry[2] != ' ' {
			continue
		}
		x, y := entry[0], entry[1]
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			i++
			continue
		}
		if x != '?' || y != '?' {
			continue
		}
		rel := string(entry[3:])
		if strings.HasSuffix(rel, "/") {
			continue
		}
		if isAppleDoubleFile(filepath.Join(w.Dir, filepath.FromSlash(rel))) {
			excluded = append(excluded, rel)
		}
	}
	return excluded, nil
}

var appleDoubleMagic = [4]byte{0x00, 0x05, 0x16, 0x07}

func isAppleDoubleFile(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var header [4]byte
	_, err = io.ReadFull(f, header[:])
	return err == nil && header == appleDoubleMagic
}

// diffStaged compares the index with BaseSHA, or with HEAD when it is empty.
func (w *Worktree) diffStaged(ctx context.Context, format ...string) ([]byte, error) {
	args := []string{"diff", "--cached"}
	if w.BaseSHA != "" {
		args = []string{"diff-index", "--cached", w.BaseSHA}
	}
	args = slices.Insert(args, 2, append(format, "--ignore-submodules=none")...)
	out, err := w.runner.Output(ctx, w.Dir, args...)
	if err != nil {
		return nil, fmt.Errorf("git diff in worktree: %w", err)
	}
	return out, nil
}

func (w *Worktree) checkUntrackedEmbeddedRepos(ctx context.Context) error {
	// --ignore-submodules=all skips scanning existing populated submodules while
	// still reporting untracked embedded repositories as "?? <dir>/".
	out, err := w.runner.Output(ctx, w.Dir, "status", "--porcelain=v1", "-z", "-uall", "--ignore-submodules=all")
	if err != nil {
		return fmt.Errorf("git status in worktree: %w", err)
	}
	candidates := parseUntrackedEmbeddedRepos(out)
	if len(candidates) == 0 {
		return nil
	}
	unregistered, err := w.filterUnregisteredGitlinks(ctx, candidates, w.registeredWorktreeSubmodulePaths, true)
	if err != nil {
		return err
	}
	if len(unregistered) > 0 {
		return &EmbeddedRepoError{Paths: unregistered}
	}
	return nil
}

func (w *Worktree) checkNewGitlinks(ctx context.Context, gitlinks []gitlink) error {
	var candidates []string
	for _, link := range gitlinks {
		if link.added {
			candidates = append(candidates, link.path)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	unregistered, err := w.filterUnregisteredGitlinks(ctx, candidates, w.registeredStagedSubmodulePaths, false)
	if err != nil {
		return err
	}
	if len(unregistered) > 0 {
		return &EmbeddedRepoError{Paths: unregistered}
	}
	return nil
}

func (w *Worktree) filterUnregisteredGitlinks(
	ctx context.Context,
	candidates []string,
	registeredFn func(context.Context) (map[string]struct{}, error),
	checkBase bool,
) ([]string, error) {
	sorted := slices.Clone(candidates)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)

	registered, err := registeredFn(ctx)
	if err != nil {
		return nil, fmt.Errorf("check embedded git repositories (%s): %w", formatQuotedPaths(sorted), err)
	}
	remaining := make([]string, 0, len(sorted))
	for _, p := range sorted {
		if _, ok := registered[p]; !ok {
			remaining = append(remaining, p)
		}
	}
	if len(remaining) == 0 || !checkBase {
		return remaining, nil
	}

	baseGitlinks, err := w.baseGitlinkPaths(ctx, remaining)
	if err != nil {
		return nil, fmt.Errorf("check embedded git repositories (%s): %w", formatQuotedPaths(remaining), err)
	}
	unregistered := make([]string, 0, len(remaining))
	for _, p := range remaining {
		if _, ok := baseGitlinks[p]; !ok {
			unregistered = append(unregistered, p)
		}
	}
	return unregistered, nil
}

const gitmodulesSubmodulePattern = `^submodule\..*\.(path|url)$`

func (w *Worktree) registeredWorktreeSubmodulePaths(ctx context.Context) (map[string]struct{}, error) {
	info, err := os.Lstat(filepath.Join(w.Dir, ".gitmodules"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat .gitmodules: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	out, err := w.runner.Output(ctx, w.Dir, "config", "--no-includes", "--file", ".gitmodules", "--null", "--get-regexp", gitmodulesSubmodulePattern)
	if err != nil {
		if gitcmd.IsExitCode(err, 1) {
			return nil, nil
		}
		return nil, fmt.Errorf("read .gitmodules: %w", err)
	}
	return parseGitmodulesSubmodulePaths(out), nil
}

func (w *Worktree) registeredStagedSubmodulePaths(ctx context.Context) (map[string]struct{}, error) {
	out, err := w.runner.Output(ctx, w.Dir, "ls-files", "-z", "--stage", "--", ".gitmodules")
	if err != nil {
		return nil, fmt.Errorf("inspect staged .gitmodules: %w", err)
	}
	if !hasRegularIndexBlob(out) {
		return nil, nil
	}
	out, err = w.runner.Output(ctx, w.Dir, "config", "--no-includes", "--blob", ":0:.gitmodules", "--null", "--get-regexp", gitmodulesSubmodulePattern)
	if err != nil {
		if gitcmd.IsExitCode(err, 1) {
			return nil, nil
		}
		return nil, fmt.Errorf("read staged .gitmodules: %w", err)
	}
	return parseGitmodulesSubmodulePaths(out), nil
}

func hasRegularIndexBlob(lsFilesOut []byte) bool {
	for entry := range bytes.SplitSeq(lsFilesOut, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		meta, _, ok := bytes.Cut(entry, []byte{'\t'})
		if !ok {
			continue
		}
		fields := strings.Fields(string(meta))
		if len(fields) >= 3 && (fields[0] == "100644" || fields[0] == "100755") && fields[2] == "0" {
			return true
		}
	}
	return false
}

func parseGitmodulesSubmodulePaths(out []byte) map[string]struct{} {
	pathsByName := make(map[string]string)
	hasURL := make(map[string]bool)
	for entry := range bytes.SplitSeq(out, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		keyBytes, valBytes, ok := bytes.Cut(entry, []byte{'\n'})
		if !ok {
			continue
		}
		rest, ok := strings.CutPrefix(string(keyBytes), "submodule.")
		if !ok {
			continue
		}
		val := string(valBytes)
		if name, ok := strings.CutSuffix(rest, ".path"); ok && name != "" {
			pathsByName[name] = val
		} else if name, ok := strings.CutSuffix(rest, ".url"); ok && name != "" {
			hasURL[name] = val != ""
		}
	}
	paths := make(map[string]struct{}, len(pathsByName))
	for name, p := range pathsByName {
		if p != "" && hasURL[name] {
			paths[p] = struct{}{}
		}
	}
	return paths
}

func (w *Worktree) baseGitlinkPaths(ctx context.Context, candidates []string) (map[string]struct{}, error) {
	baseRef := w.BaseSHA
	if baseRef == "" {
		if _, err := w.runner.Output(ctx, w.Dir, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
			if gitcmd.IsExitCode(err, 1) {
				return nil, nil
			}
			return nil, fmt.Errorf("resolve HEAD in worktree: %w", err)
		}
		baseRef = "HEAD"
	}
	args := make([]string, 0, len(candidates)+5)
	args = append(args, "ls-tree", "-r", "-z", baseRef, "--")
	for _, p := range candidates {
		args = append(args, ":(literal)"+p)
	}
	out, err := w.runner.Output(ctx, w.Dir, args...)
	if err != nil {
		return nil, fmt.Errorf("git ls-tree in worktree: %w", err)
	}
	gitlinks := make(map[string]struct{})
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
		gitlinks[string(pathBytes)] = struct{}{}
	}
	return gitlinks, nil
}

func parseUntrackedEmbeddedRepos(statusOut []byte) []string {
	var paths []string
	entries := bytes.Split(statusOut, []byte{0})
	for i := 0; i < len(entries); i++ {
		entry := entries[i]
		if len(entry) < 4 || entry[2] != ' ' {
			continue
		}
		x, y := entry[0], entry[1]
		if x == 'R' || x == 'C' || y == 'R' || y == 'C' {
			i++
			continue
		}
		if x == '?' && y == '?' {
			if trimmed, ok := strings.CutSuffix(string(entry[3:]), "/"); ok && trimmed != "" {
				paths = append(paths, trimmed)
			}
		}
	}
	return paths
}

// checkSubmoduleCommits returns an error naming submodules whose new commit may
// be only in this worktree. The patch would hold just the commit's ID.
func (w *Worktree) checkSubmoduleCommits(ctx context.Context, gitlinks []gitlink) error {
	var local []string
	for _, link := range gitlinks {
		if link.inBase {
			continue
		}
		dir := filepath.Join(w.Dir, filepath.FromSlash(link.path))
		if _, err := os.Lstat(filepath.Join(dir, ".git")); errors.Is(err, os.ErrNotExist) {
			// Git can still have its commits, for example after a deinit.
			local = append(local, link.path)
			continue
		}
		out, err := w.runner.Output(ctx, dir, "rev-list", "--max-count=1", link.commit, "--not", "--remotes")
		if err != nil {
			return fmt.Errorf("check commit of submodule %q: %w", link.path, err)
		}
		if len(out) > 0 {
			local = append(local, link.path)
		}
	}
	if len(local) > 0 {
		return fmt.Errorf("new commit of submodule %s was not found on a branch of its remote, and a patch cannot hold it", formatQuotedPaths(local))
	}
	return nil
}

// gitlink is a submodule entry that differs from the base.
type gitlink struct {
	path, commit string
	added        bool
	// inBase means that a submodule had this commit in the base, for example at
	// another path, so the commit is not new.
	inBase bool
}

func parseGitlinks(rawDiff []byte) []gitlink {
	var links []gitlink
	baseCommits := map[string]bool{}
	fields := bytes.Split(rawDiff, []byte{0})
	for i := 0; i+1 < len(fields); i++ {
		header := string(fields[i])
		if !strings.HasPrefix(header, ":") {
			continue
		}
		parts := strings.Fields(header[1:])
		if len(parts) < 5 {
			continue
		}
		oldMode, newMode := parts[0], parts[1]
		i++
		pathField := string(fields[i])
		if newMode == "160000" && pathField != "" {
			links = append(links, gitlink{path: pathField, commit: parts[3], added: oldMode != "160000"})
		}
		if oldMode == "160000" {
			baseCommits[parts[2]] = true
		}
	}
	for i := range links {
		links[i].inBase = baseCommits[links[i].commit]
	}
	return links
}

// checkSubmodulesClean returns an error naming submodules with modified or
// untracked files, or with a commit that git add left out.
func (w *Worktree) checkSubmodulesClean(ctx context.Context) error {
	// A submodule's own configuration can hide its untracked files.
	runner := w.runner.WithConfig("status.showUntrackedFiles", "normal")
	out, err := runner.Output(ctx, w.Dir,
		"status", "--porcelain=v2", "-z", "--no-renames", "--ignore-submodules=none")
	if err != nil {
		return fmt.Errorf("git status in worktree: %w", err)
	}
	var dirty, unstaged []string
	for entry := range strings.SplitSeq(string(out), "\x00") {
		// 1 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <path>, where <sub> is
		// S<commit><modified><untracked> for a submodule.
		fields := strings.SplitN(entry, " ", 9)
		// git add resolves every conflict, except in a submodule that it ignores:
		// u <XY> <sub> <m1> <m2> <m3> <mW> <h1> <h2> <h3> <path>
		if conflict := strings.SplitN(entry, " ", 11); len(conflict) == 11 && conflict[0] == "u" {
			unstaged = append(unstaged, conflict[10])
			continue
		}
		if len(fields) != 9 || fields[0] != "1" || !strings.HasPrefix(fields[2], "S") {
			continue
		}
		if strings.ContainsAny(fields[2], "MU") {
			dirty = append(dirty, fields[8])
		} else if fields[2][1] == 'C' {
			unstaged = append(unstaged, fields[8])
		}
	}
	if len(unstaged) > 0 {
		return fmt.Errorf("new commit of submodule %s is not staged, because its ignore setting hides it from git add", formatQuotedPaths(unstaged))
	}
	if len(dirty) > 0 {
		return fmt.Errorf("uncommitted changes in submodule %s cannot be captured in a patch", formatQuotedPaths(dirty))
	}
	return nil
}

const patchApplyTimeout = 10 * time.Minute

// ApplyPatch applies a binary patch to the working tree containing repoPath.
// Patch paths are relative to the top of that working tree.
//
// Once git apply begins modifying the working tree, ApplyPatch lets it finish
// (up to a bounded timeout) even if ctx is canceled, so an interrupted request
// does not leave half the patch on disk.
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
	var stderr []byte
	var runCtx context.Context
	if checkOnly {
		runCtx = ctx
		_, stderr, err = runner.Run(ctx, root, strings.NewReader(patch), args...)
	} else {
		// Prepare the git apply environment (including any safe.directory
		// reads) under the caller's context, and detach from cancellation only
		// after all pre-apply config probes succeed so git apply never starts
		// on a canceled context.
		prepared := runner.Command(ctx, root, args...)
		if err := ctx.Err(); err != nil {
			return err
		}
		var cancel context.CancelFunc
		runCtx, cancel = context.WithTimeout(context.WithoutCancel(ctx), patchApplyTimeout)
		defer cancel()
		// prepared.Env already contains the stripped environment, config
		// overrides, and forwarded safe.directory entries; disabling forwarding
		// ensures no further config probes run before git apply starts.
		applyRunner := gitcmd.Runner{
			Env:                         prepared.Env,
			DisableSafeDirectoryForward: true,
		}
		_, stderr, err = applyRunner.Run(runCtx, root, strings.NewReader(patch), args...)
	}
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(string(stderr))
	if checkOnly && isPatchConflict(msg) {
		return &PatchConflictError{Detail: msg}
	}
	if !checkOnly && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("git apply timed out (working tree may be partially modified): %w", err)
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
// global and system git config. Git for Windows sets core.autocrlf there, and
// git apply needs it to match a CRLF checkout.
func withCheckoutLineEndings(ctx context.Context, runner gitcmd.Runner, root string) (gitcmd.Runner, error) {
	// A key without a value means true.
	return forwardUserConfig(ctx, runner, root, "bool-or-str", "core.autocrlf", "core.eol")
}

// forwardUserConfig gives runner the named settings from the user's global and
// system git config, which runner hides.
func forwardUserConfig(ctx context.Context, runner gitcmd.Runner, dir, valueType string, keys ...string) (gitcmd.Runner, error) {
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
	for _, key := range keys {
		// The repository's own setting, or the caller's, comes first.
		if _, err := runner.Output(ctx, dir, "config", "--get", key); err == nil {
			continue
		} else if ctx.Err() != nil {
			return runner, ctx.Err()
		}
		out, err := user.Output(ctx, dir, "config", "--type="+valueType, "--get", key)
		if gitcmd.IsExitCode(err, 1) {
			continue
		}
		if err != nil {
			return runner, fmt.Errorf("read %s: %w", key, err)
		}
		runner = runner.WithConfig(key, strings.TrimRight(string(out), "\r\n"))
	}
	return runner, nil
}

func isPatchConflict(msg string) bool {
	return strings.Contains(msg, "patch failed") ||
		strings.Contains(msg, "does not apply") ||
		strings.Contains(msg, "already exists in working directory") ||
		strings.Contains(msg, "already exists in index")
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
