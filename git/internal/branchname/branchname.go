// Package branchname provides shared Unicode precomposition and exact local
// branch lookup helpers for git packages.
package branchname

import (
	"context"
	"fmt"
	"runtime"
	"strings"

	"golang.org/x/text/unicode/norm"
)

// OutputFunc executes a git command in dir and returns its stdout.
type OutputFunc func(ctx context.Context, dir string, args ...string) ([]byte, error)

// PrecomposeUnicode reports whether Git precomposes Unicode branch and path
// names in repoDir (core.precomposeunicode, defaulting to true on macOS).
func PrecomposeUnicode(ctx context.Context, repoDir string, output OutputFunc) bool {
	out, err := output(ctx, repoDir, "config", "--type=bool", "--get", "core.precomposeunicode")
	if err == nil {
		return strings.TrimSpace(string(out)) == "true"
	}
	return runtime.GOOS == "darwin"
}

// Match reports whether actual is expected or its NFC-precomposed spelling when
// precompose is enabled. Git's core.precomposeunicode only converts non-NFC
// spellings to NFC, so an NFD or mixed-form actual ref never matches a
// different input spelling.
func Match(actual, expected string, precompose bool) bool {
	if actual == expected {
		return true
	}
	if !precompose {
		return false
	}
	return actual == norm.NFC.String(expected)
}

// ExactLocalExists reports whether Git lists refs/heads/<branch> with the exact
// byte spelling of branch, without precomposition fallback.
func ExactLocalExists(ctx context.Context, repoDir, branch string, output OutputFunc) (bool, error) {
	want := "refs/heads/" + branch
	out, err := output(ctx, repoDir, "for-each-ref", "--format=%(refname)", want)
	if err != nil {
		return false, fmt.Errorf("git for-each-ref: %w", err)
	}
	for line := range strings.SplitSeq(strings.TrimRight(string(out), "\r\n"), "\n") {
		if strings.TrimSuffix(line, "\r") == want {
			return true, nil
		}
	}
	return false, nil
}
