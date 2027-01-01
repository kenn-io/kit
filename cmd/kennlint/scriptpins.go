package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	pathpkg "path"
	"slices"
	"strings"

	"go.kenn.io/kit/lint/scriptpins"
)

// scriptPinSkipDirs hold fixtures and other projects' files.
var scriptPinSkipDirs = []string{"testdata", "vendor", "node_modules"}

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
		if path == "" || slices.ContainsFunc(strings.Split(path, "/"), func(dir string) bool { return slices.Contains(scriptPinSkipDirs, dir) }) {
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
