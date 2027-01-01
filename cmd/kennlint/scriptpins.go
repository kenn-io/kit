package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	pathpkg "path"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/kit/lint/scriptpins"
)

// scriptPinSkipDirs hold fixtures and other projects' files.
var scriptPinSkipDirs = []string{"testdata", "vendor", "node_modules"}

// skipScript reports whether file is in a skipped directory. Naming that
// directory, or something in it, scans it.
func skipScript(file string, paths []string) bool {
	skipped := func(file string) bool {
		return slices.ContainsFunc(strings.Split(file, "/"), func(dir string) bool { return slices.Contains(scriptPinSkipDirs, dir) })
	}
	return skipped(file) && !slices.ContainsFunc(paths, func(path string) bool {
		below, ok := strings.CutPrefix(file, pathpkg.Clean(filepath.ToSlash(path)))
		return ok && (below == "" || below[0] == '/') && !skipped(below)
	})
}

// runScriptCheck scans git-tracked files under each path (or the current
// directory) and prints one line per finding. It returns the number of
// findings. A path without tracked files is an error, so that a misspelled one
// does not pass.
func runScriptCheck(ctx context.Context, paths []string, stdout io.Writer, scan func(string, []byte) ([]scriptpins.Finding, error), message func(scriptpins.Finding) string) (int, error) {
	args := []string{"ls-files", "-z", "--cached", "--deduplicate"}
	if len(paths) > 0 {
		args = append(args, "--error-unmatch")
	}
	out, err := frontmatterGit(ctx, ".", append(append(args, "--"), paths...)...)
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 1 {
		for _, path := range paths {
			if files, err := frontmatterGit(ctx, ".", "ls-files", "--", path); err == nil && len(files) == 0 {
				return 0, fmt.Errorf("no tracked file matches %q; check the spelling, or `git add` it", path)
			}
		}
	}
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
	for path := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		if path == "" || skipScript(path, paths) {
			continue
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
		for _, f := range findings {
			fmt.Fprintf(stdout, "%s:%d:%d: %s\n", path, f.Line, f.Column, message(f))
		}
		total += len(findings)
	}
	return total, nil
}
