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
// current directory, relative to the repository. It leaves out skipped
// directories below a path. A path without tracked files is an error, so that a
// misspelled one does not pass.
func scriptFiles(ctx context.Context, paths []string) ([]string, error) {
	named := len(paths) > 0
	if !named {
		paths = []string{"."}
	}
	top, err := frontmatterGit(ctx, ".", "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, err
	}
	roots, err := frontmatterPaths(strings.TrimSpace(string(top)), paths)
	if err != nil {
		return nil, err
	}
	files := map[string]bool{}
	for i, path := range paths {
		out, err := frontmatterGit(ctx, ".", "ls-files", "-z", "--cached", "--deduplicate", "--full-name", "--", path)
		if err != nil {
			return nil, err
		}
		if named && len(out) == 0 {
			return nil, fmt.Errorf("no tracked file matches %q; check the spelling, or `git add` it", path)
		}
		for file := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
			below := strings.Split(strings.TrimPrefix(file, roots[i]+"/"), "/")
			skipped := slices.ContainsFunc(below, func(dir string) bool { return slices.Contains(scriptPinSkipDirs, dir) })
			if file != "" && (file == roots[i] || !skipped) {
				files[file] = true
			}
		}
	}
	return slices.Sorted(maps.Keys(files)), nil
}

// runScriptCheck scans the files that scriptFiles lists and prints one line per
// finding of the named check. It returns the number of findings.
func runScriptCheck(ctx context.Context, name string, paths []string, stdout io.Writer, scan func(string, []byte) ([]scriptpins.Finding, error), message func(scriptpins.Finding) string) (int, error) {
	files, err := scriptFiles(ctx, paths)
	if err != nil {
		return 0, err
	}
	prefix, err := frontmatterGit(ctx, ".", "rev-parse", "--show-prefix")
	if err != nil {
		return 0, err
	}
	dir := strings.TrimSuffix(string(prefix), "\n")
	total := 0
	for _, file := range files {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		path, err := filepath.Rel(filepath.FromSlash(dir), filepath.FromSlash(file))
		if err != nil {
			return total, err
		}
		path = filepath.ToSlash(path)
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
		findings, err := scan(file, src)
		if err != nil {
			return total, fmt.Errorf("%s: %w", path, err)
		}
		keep := "put `# kennlint:ignore " + name + ": <reason>` on the line above the command"
		if strings.EqualFold(pathpkg.Base(file), "package.json") {
			keep = "move the command to a shell script or a mise task, because package.json has no comments; if it is still reported there, " + keep
		}
		for _, f := range findings {
			fmt.Fprintf(stdout, "%s:%d:%d: %s; to keep it, %s\n", path, f.Line, f.Column, message(f), keep)
		}
		total += len(findings)
	}
	return total, nil
}
