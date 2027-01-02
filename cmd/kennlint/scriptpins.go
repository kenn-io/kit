package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/kit/lint/scriptpins"
)

// scriptPinSkipDirs hold fixtures and other projects' files.
var scriptPinSkipDirs = []string{"testdata", "vendor", "node_modules"}

// scriptFiles lists the git-tracked files that each path names, or those in the
// current directory. It leaves out skipped directories below a path. A path
// without tracked files is an error, so that a misspelled one does not pass.
func scriptFiles(ctx context.Context, paths []string) ([]string, error) {
	named := len(paths) > 0
	if !named {
		paths = []string{"."}
	}
	files := map[string]bool{}
	for _, path := range paths {
		out, err := frontmatterGit(ctx, ".", "ls-files", "-z", "--cached", "--deduplicate", "--", path)
		if err != nil {
			return nil, err
		}
		if named && len(out) == 0 {
			return nil, fmt.Errorf("no tracked file matches %q; check the spelling, or `git add` it", path)
		}
		root, err := relativePath(path)
		if err != nil {
			return nil, err
		}
		for file := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
			below := strings.Split(strings.TrimPrefix(file, root), "/")
			if file != "" && !slices.ContainsFunc(below, func(dir string) bool { return slices.Contains(scriptPinSkipDirs, dir) }) {
				files[file] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(files)), nil
}

// relativePath spells path as git ls-files does.
func relativePath(path string) (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(path) {
		path = filepath.Join(dir, path)
	} else if target, err := filepath.EvalSymlinks(path); err == nil {
		// An absolute path can name the current directory through a symlink.
		path = target
		if dir, err = filepath.EvalSymlinks(dir); err != nil {
			return "", err
		}
	}
	path, err = filepath.Rel(dir, path)
	return filepath.ToSlash(path), err
}

// runScriptCheck scans the files that scriptFiles lists and prints one line per
// finding of the named check. It returns the number of findings.
func runScriptCheck(ctx context.Context, name string, paths []string, stdout io.Writer, scan func(string, []byte) ([]scriptpins.Finding, error), message func(scriptpins.Finding) string) (int, error) {
	files, err := scriptFiles(ctx, paths)
	if err != nil {
		return 0, err
	}
	// The scan needs the path in the repository, because .github decides how to
	// read a file.
	prefix, err := frontmatterGit(ctx, ".", "rev-parse", "--show-prefix")
	if err != nil {
		return 0, err
	}
	dir := strings.TrimSuffix(string(prefix), "\n")
	total := 0
	for _, path := range files {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		info, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue // deleted but not staged
		}
		if err != nil {
			return total, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return total, err
		}
		findings, err := scan(pathpkg.Join(dir, path), src)
		if err != nil {
			return total, fmt.Errorf("%s: %w", path, err)
		}
		keep := "add `# kennlint:ignore " + name + ": <reason>`"
		if strings.EqualFold(pathpkg.Base(path), "package.json") {
			keep = "move the command to a script or a mise task, because package.json has no comments"
		}
		for _, f := range findings {
			fmt.Fprintf(stdout, "%s:%d:%d: %s; to keep it, %s\n", path, f.Line, f.Column, message(f), keep)
		}
		total += len(findings)
	}
	return total, nil
}
