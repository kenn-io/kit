// Package gitrepo contains repository and ref helpers built on git.
//
// The functions in this package shell out through git/cmd's defensive Runner,
// so inherited git environment variables and global config do not silently
// affect repository discovery, ref checks, or worktree inspection.
package gitrepo

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	gitcmd "go.kenn.io/kit/git/cmd"
	"go.kenn.io/kit/git/internal/branchname"
)

var runner = gitcmd.New()

var hexRefPattern = regexp.MustCompile(`\A[0-9A-Fa-f]+\z`)

// NormalizePath converts git output paths to native paths, including MSYS
// /c/Users style paths on Windows.
func NormalizePath(path string) string {
	path = strings.TrimSpace(path)
	if runtime.GOOS == "windows" && len(path) >= 3 && path[0] == '/' {
		if ((path[1] >= 'a' && path[1] <= 'z') || (path[1] >= 'A' && path[1] <= 'Z')) && path[2] == '/' {
			path = strings.ToUpper(string(path[1])) + ":" + path[2:]
		}
	}
	return filepath.FromSlash(path)
}

// Root returns the top-level checkout root for path.
func Root(ctx context.Context, path string) (string, error) {
	out, err := runner.Output(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("git rev-parse --show-toplevel: %w", err)
	}
	return NormalizePath(string(out)), nil
}

// GitDir returns the absolute path to the checkout's git directory.
func GitDir(ctx context.Context, path string) (string, error) {
	out, err := runner.Output(ctx, path, "rev-parse", "--git-dir")
	if err != nil {
		return "", fmt.Errorf("git rev-parse --git-dir: %w", err)
	}
	gitDir := NormalizePath(string(out))
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(path, gitDir)
	}
	return filepath.Clean(gitDir), nil
}

// location holds the answers of one git rev-parse about a checkout. A field is
// empty where Git has no answer: topLevel in a bare repository, for example.
type location struct {
	hooks     string // --git-path hooks, relative to the queried path or absolute
	prefix    string // the queried path below topLevel
	isBare    bool
	gitDir    string
	commonDir string
	topLevel  string
}

// locate asks Git for everything about path's checkout in one process.
func locate(ctx context.Context, path string) (location, error) {
	// Git echoes an option it does not know, which marks where an answer ends
	// even when a path contains a line break. The mark is random, so no path
	// contains it. Git stops at the first question that it cannot answer.
	next := "--kit-" + rand.Text()
	out, err := runner.Output(ctx, path, "rev-parse",
		"--git-path", "hooks", next, "--show-prefix", next, "--is-bare-repository", next,
		"--path-format=absolute", "--git-dir", next, "--git-common-dir", next, "--show-toplevel")
	loc, parseErr := parseLocation(string(out), next)
	if parseErr != nil {
		if err == nil {
			err = parseErr
		}
		return location{}, fmt.Errorf("git rev-parse: %w", err)
	}
	return loc, nil
}

func parseLocation(out, next string) (location, error) {
	var loc location
	var bare string
	fields := []*string{&loc.hooks, &loc.prefix, &bare, &loc.gitDir, &loc.commonDir, &loc.topLevel}
	for i, answer := range strings.SplitN(out, "\n"+next+"\n", len(fields)) {
		*fields[i] = NormalizePath(answer)
	}
	if loc.commonDir == "" {
		return location{}, fmt.Errorf("unexpected output %q", out)
	}
	// Before 2.31, Git echoes --path-format like any option it does not know,
	// and then prints relative paths.
	if !filepath.IsAbs(loc.gitDir) || !filepath.IsAbs(loc.commonDir) {
		return location{}, errors.New("no absolute paths in the answer; Git 2.31 or later is required")
	}
	loc.isBare = bare == "true"
	return loc, nil
}

// MainRoot returns the main repository root, resolving through linked worktrees.
func MainRoot(ctx context.Context, path string) (string, error) {
	loc, err := locate(ctx, path)
	if err != nil {
		return "", err
	}
	return loc.mainRoot(ctx, path)
}

func (loc location) mainRoot(ctx context.Context, path string) (string, error) {
	if loc.gitDir != loc.commonDir {
		root, isBare, err := mainCheckout(ctx, loc.commonDir)
		if err != nil {
			return "", err
		}
		if !isBare {
			return root, nil
		}
	}
	return loc.root(ctx, path)
}

// mainCheckout returns the main checkout that belongs to commonDir, or isBare
// when there is none. A Git directory named .git without core.worktree counts
// as belonging to its parent folder, as it does for Git.
func mainCheckout(ctx context.Context, commonDir string) (root string, isBare bool, err error) {
	dir := commonDir
	if filepath.Base(commonDir) == ".git" {
		dir = filepath.Dir(commonDir)
	}
	// Name the Git directory instead of running in it: a safe.directory entry
	// for a checkout does not cover commands inside its Git directory. Git then
	// takes the current directory as the checkout unless core.worktree is set.
	out, err := runner.Output(ctx, dir, "--git-dir="+commonDir, "rev-parse", "--is-bare-repository", "--show-toplevel")
	bare, top, _ := strings.Cut(string(out), "\n")
	if bare == "true" {
		return "", true, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("inspect main repository: %w", err)
	}
	root = strings.TrimSuffix(top, "\n")
	if runtime.GOOS == "windows" {
		root = NormalizePath(root) // elsewhere it would cut a space off the name
	}
	if sameDir(root, commonDir) {
		return "", false, fmt.Errorf("the working tree of %s is unknown", commonDir)
	}
	return root, false, nil
}

func (loc location) root(ctx context.Context, path string) (string, error) {
	if loc.topLevel == "" {
		return Root(ctx, path) // reports why there is none
	}
	return loc.topLevel, nil
}

// CurrentBranch returns the current local branch, or "" for detached HEAD.
func CurrentBranch(ctx context.Context, path string) string {
	out, err := runner.Output(ctx, path, "symbolic-ref", "HEAD")
	if err != nil {
		return ""
	}
	ref := strings.TrimSpace(string(out))
	return strings.TrimPrefix(ref, "refs/heads/")
}

// IsUnbornHead reports whether path is a repo whose HEAD points at a missing
// branch ref. Corrupt refs and non-repos return false.
func IsUnbornHead(ctx context.Context, path string) bool {
	out, err := runner.Output(ctx, path, "symbolic-ref", "-q", "HEAD")
	if err != nil {
		return false
	}
	ref := strings.TrimSpace(string(out))
	if ref == "" {
		return false
	}
	return runner.Command(ctx, path, "rev-parse", "--verify", ref).Run() != nil
}

// RefExists reports whether fullRef resolves in path.
func RefExists(ctx context.Context, path, fullRef string) bool {
	return runner.Command(ctx, path, "rev-parse", "--verify", "--quiet", fullRef).Run() == nil
}

// Resolve resolves ref to a SHA.
func Resolve(ctx context.Context, path, ref string) (string, error) {
	// Without --verify, rev-parse echoes the name of an existing file or folder.
	out, err := runner.Output(ctx, path, "rev-parse", "--verify", "--end-of-options", ref)
	if err != nil {
		return "", fmt.Errorf("git rev-parse: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// IsAncestor reports whether ancestor is reachable from descendant.
func IsAncestor(ctx context.Context, path, ancestor, descendant string) (bool, error) {
	_, _, err := runner.Run(ctx, path, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if gitcmd.IsExitCode(err, 1) {
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor: %w", err)
}

// HasUncommittedChanges reports whether path has staged, unstaged, or untracked
// changes, including inside submodules, whatever its status configuration hides.
func HasUncommittedChanges(ctx context.Context, path string) (bool, error) {
	// Set as configuration, untracked file reporting also applies in submodules.
	out, err := runner.WithConfig("status.showUntrackedFiles", "normal").
		Output(ctx, path, "status", "--porcelain", "--ignore-submodules=none")
	if err != nil {
		return false, fmt.Errorf("git status: %w", err)
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// WorktreePathForBranch returns the existing checkout path for branch when it
// is checked out in a non-stale worktree. It fails while a rebase or bisect has
// detached a worktree from branch, because git keeps the branch in use there.
func WorktreePathForBranch(ctx context.Context, repoPath, branch string) (string, bool, error) {
	if branch == "" {
		return repoPath, true, nil
	}
	opCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := runner.Output(opCtx, repoPath, "worktree", "list", "--porcelain")
	if err != nil {
		return "", false, fmt.Errorf("git worktree list: %w", err)
	}
	var entries []worktreeEntry
	var detached []string
	var currentPath, currentBranch string
	worktrees := 0 // Git lists the main worktree first
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if path, ok := strings.CutPrefix(line, "worktree "); ok {
			currentPath = NormalizePath(path)
			currentBranch = ""
			worktrees++
		} else if ref, ok := strings.CutPrefix(line, "branch "); ok {
			currentBranch = strings.TrimPrefix(ref, "refs/heads/")
		} else if line == "detached" {
			detached = append(detached, currentPath)
		} else if line == "prunable" || strings.HasPrefix(line, "prunable ") {
			// The folder may exist again, but it is not a worktree any more.
			currentBranch = ""
		} else if line == "" && currentPath != "" {
			if currentBranch != "" {
				entries = append(entries, worktreeEntry{currentPath, currentBranch, worktrees == 1})
			}
			currentPath, currentBranch = "", ""
		}
	}
	if currentPath != "" && currentBranch != "" {
		entries = append(entries, worktreeEntry{currentPath, currentBranch, worktrees == 1})
	}
	precompose := branchname.PrecomposeUnicode(opCtx, repoPath, runner.Output)
	if path, ok, err := findWorktreeEntry(opCtx, repoPath, branch, entries, false); ok || err != nil {
		return path, ok, err
	}
	allowPrecomposedFallback := false
	if precompose {
		exactExists, err := branchname.ExactLocalExists(opCtx, repoPath, branch, runner.Output)
		if err != nil {
			return "", false, err
		}
		allowPrecomposedFallback = !exactExists
	}
	if allowPrecomposedFallback {
		if path, ok, err := findWorktreeEntry(opCtx, repoPath, branch, entries, true); ok || err != nil {
			return path, ok, err
		}
	}
	if len(detached) == 0 {
		return repoPath, false, nil
	}
	repo, err := locate(opCtx, repoPath)
	if err != nil {
		return "", false, err
	}
	common, err := os.Stat(repo.commonDir)
	if err != nil {
		return "", false, err
	}
	for _, path := range detached {
		// The folder can be gone or hold another repository by now. A prefix
		// means that Git found the checkout around it.
		loc, err := locate(opCtx, path)
		if err != nil || loc.prefix != "" || !operationOn(loc.gitDir, branch, allowPrecomposedFallback) {
			continue
		}
		if other, err := os.Stat(loc.commonDir); err == nil && os.SameFile(common, other) {
			return "", false, fmt.Errorf("branch %s is being rebased or bisected in %s", branch, path)
		}
	}
	return repoPath, false, opCtx.Err()
}

type worktreeEntry struct {
	path, branch string
	isMain       bool
}

func findWorktreeEntry(ctx context.Context, repoPath, branch string, entries []worktreeEntry, precompose bool) (string, bool, error) {
	for _, e := range entries {
		if !branchname.Match(e.branch, branch, precompose) {
			continue
		}
		path := e.path
		if e.isMain {
			// Git prints its own directory here for a submodule or a clone with
			// a separate Git directory.
			repo, err := locate(ctx, repoPath)
			if err != nil {
				return "", false, err
			}
			path = repo.topLevel
			if path == "" || repo.gitDir != repo.commonDir {
				var isBare bool
				path, isBare, err = mainCheckout(ctx, repo.commonDir)
				if err != nil {
					return "", false, fmt.Errorf("find the checkout of branch %s: %w", branch, err)
				}
				if isBare {
					continue
				}
			}
		}
		if _, err := os.Stat(path); err == nil {
			return path, true, nil
		}
	}
	return "", false, nil
}

func sameDir(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
}

// operationOn reports whether a rebase or bisect that started on branch is
// running in gitDir. Git keeps the branch name there while HEAD is detached.
func operationOn(gitDir, branch string, precompose bool) bool {
	for _, name := range []string{"rebase-merge/head-name", "rebase-apply/head-name", "BISECT_START"} {
		data, err := os.ReadFile(filepath.Join(gitDir, filepath.FromSlash(name)))
		if err == nil && branchname.Match(strings.TrimPrefix(strings.TrimRight(string(data), "\r\n"), "refs/heads/"), branch, precompose) {
			return true
		}
	}
	return false
}

// HooksPath returns the effective hooks directory, resolving relative paths
// against the main repository root so linked worktrees share hooks correctly.
// In a bare repository, relative paths resolve against the repository's git
// directory, matching Git.
//
// The exception is a relative core.hooksPath naming a directory tracked by
// git, such as a committed .githooks or Husky's .husky/_ when .husky has
// tracked files. Git resolves it from the root of the worktree running the
// hook, so each worktree uses the copy on its own branch.
func HooksPath(ctx context.Context, repoPath string) (string, error) {
	loc, err := locate(ctx, repoPath)
	if err != nil {
		return "", fmt.Errorf("resolve hooks path: %w", err)
	}
	if filepath.IsAbs(loc.hooks) {
		return loc.hooks, nil
	}
	if loc.isBare {
		// Git runs these hooks in the git directory, so ask from there.
		out, err := runner.Output(ctx, loc.gitDir, "--git-dir="+loc.gitDir, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
		if err != nil {
			return "", fmt.Errorf("git rev-parse --git-path hooks: %w", err)
		}
		return NormalizePath(string(out)), nil
	}
	// git reports the path relative to repoPath, which may be a
	// subdirectory; rebase it onto the worktree root.
	hooksPath := filepath.Join(loc.prefix, loc.hooks)
	// Without core.hooksPath the hooks are in the git directory, which is
	// never tracked.
	inGitDir := loc.topLevel != "" && filepath.Join(loc.topLevel, hooksPath) == filepath.Join(loc.commonDir, "hooks")
	if !inGitDir && loc.topLevel != "" && hasTrackedHooksDir(ctx, loc.topLevel, hooksPath) {
		return filepath.Join(loc.topLevel, hooksPath), nil
	}
	root, err := loc.mainRoot(ctx, repoPath)
	if err != nil {
		return "", fmt.Errorf("resolve main repo root for hooks path: %w", err)
	}
	return filepath.Join(root, hooksPath), nil
}

// EnsureAbsoluteHooksPath rewrites relative core.hooksPath to an absolute path
// rooted at the main repository, avoiding broken hooks in linked worktrees.
//
// A relative path naming a directory tracked by git is left alone, including
// Husky's <folder>/_ layout when <folder> has tracked files. Its hooks are
// branch content and every worktree already runs its own checked-out copy;
// anchoring the shared value would make linked worktrees run the main
// checkout's hooks instead.
func EnsureAbsoluteHooksPath(ctx context.Context, repoPath string) error {
	out, err := runner.Output(ctx, repoPath, "config", "core.hooksPath")
	if err != nil {
		return nil //nolint:nilerr // git exits non-zero when core.hooksPath is unset, which means nothing to rewrite
	}
	raw := NormalizePath(string(out))
	if raw == "" || filepath.IsAbs(raw) || isGitTildePath(raw) {
		return nil
	}
	loc, err := locate(ctx, repoPath)
	if err != nil {
		return fmt.Errorf("resolve main repo root: %w", err)
	}
	if loc.topLevel != "" && hasTrackedHooksDir(ctx, loc.topLevel, raw) {
		return nil
	}
	root, err := loc.mainRoot(ctx, repoPath)
	if err != nil {
		return fmt.Errorf("resolve main repo root: %w", err)
	}
	if _, err := runner.Output(ctx, repoPath, "config", "--local", "core.hooksPath", filepath.Join(root, raw)); err != nil {
		return fmt.Errorf("update core.hooksPath to absolute: %w", err)
	}
	return nil
}

// hasTrackedHooksDir reports whether the relative hooks path raw names a
// directory with files tracked in root. Husky's generated .husky/_ counts when
// .husky has tracked files, because its scripts run the hooks there. Paths
// under .git or outside the working tree are never tracked.
func hasTrackedHooksDir(ctx context.Context, root, raw string) bool {
	// Git resolves a relative hooks path from the worktree root.
	rel := strings.TrimSuffix(filepath.ToSlash(filepath.Clean(raw)), "/_")
	files, err := runner.Output(ctx, root, "ls-files", "-z", "--", ":(literal)"+rel)
	return err == nil && len(files) > 0
}

func isGitTildePath(s string) bool {
	if s == "" || s[0] != '~' {
		return false
	}
	if len(s) == 1 {
		return true
	}
	c := s[1]
	if c == '/' || c == filepath.Separator {
		return true
	}
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_'
}

// DefaultBranch detects origin/HEAD, then local main/master.
func DefaultBranch(ctx context.Context, repoPath string) (string, error) {
	const originHead = "refs/remotes/origin/HEAD"
	out, err := runner.Output(ctx, repoPath, "for-each-ref", "--format=%(refname) %(symref)",
		originHead, "refs/heads/main", "refs/heads/master")
	if err != nil {
		return "", errors.New("could not detect default branch")
	}
	// A pattern also matches refs below it, so look for the exact names.
	target := map[string]string{}
	for line := range strings.Lines(string(out)) {
		name, symref, _ := strings.Cut(strings.TrimSpace(line), " ")
		target[name] = symref
	}
	// Git lists a symbolic ref only when the ref it points to exists.
	if branch, ok := strings.CutPrefix(target[originHead], "refs/remotes/origin/"); ok {
		return "origin/" + branch, nil
	}
	// origin/HEAD can point to a branch that exists only locally.
	if out, err := runner.Output(ctx, repoPath, "symbolic-ref", originHead); err == nil {
		branch := strings.TrimPrefix(strings.TrimSpace(string(out)), "refs/remotes/origin/")
		if branch != "" && RefExists(ctx, repoPath, "refs/heads/"+branch) {
			return branch, nil
		}
	}
	for _, branch := range []string{"main", "master"} {
		if _, ok := target["refs/heads/"+branch]; ok {
			return branch, nil
		}
	}
	return "", errors.New("could not detect default branch")
}

// ListRemotes returns configured remote names.
func ListRemotes(ctx context.Context, repoPath string) ([]string, error) {
	out, err := runner.Output(ctx, repoPath, "remote")
	if err != nil {
		return nil, fmt.Errorf("git remote: %w", err)
	}
	return strings.Fields(string(out)), nil
}

// StripRemotePrefix strips the longest configured remote prefix from ref.
func StripRemotePrefix(ctx context.Context, repoPath, ref string) string {
	if !strings.Contains(ref, "/") {
		return ref
	}
	remotes, err := ListRemotes(ctx, repoPath)
	if err != nil {
		return ref
	}
	sort.Slice(remotes, func(i, j int) bool { return len(remotes[i]) > len(remotes[j]) })
	for _, remote := range remotes {
		if stripped, ok := strings.CutPrefix(ref, remote+"/"); ok {
			return stripped
		}
	}
	return ref
}

// ShortSHA returns git's default seven-character abbreviation when possible.
func ShortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// LooksLikeSHA reports whether s looks like a 7-40 character hex commit id.
func LooksLikeSHA(s string) bool {
	return len(s) >= 7 && len(s) <= 40 && hexRefPattern.MatchString(s)
}
