package capturecheck

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// AssertDirsIdentical fails tb, without stopping it, unless the trees under
// dirA and dirB hold the same paths with the same contents. The report names
// the roots once as A and B, then lists by slash-separated relative path each
// entry missing from B, each extra entry in B, and each entry whose contents
// differ, with the SHA-256 digest of each regular file. A directory matches a
// directory, and a symbolic link inside a tree matches a link with the same
// target. A root that is a symbolic link to a directory is compared as that
// directory. A root that is not a directory, or failing to read either tree,
// stops the test.
func AssertDirsIdentical(tb testing.TB, dirA, dirB string) {
	tb.Helper()
	a, err := describeTree(dirA)
	require.NoError(tb, err)
	b, err := describeTree(dirB)
	require.NoError(tb, err)

	all := maps.Clone(a)
	maps.Copy(all, b)
	var report []string
	for _, rel := range slices.Sorted(maps.Keys(all)) {
		inA, okA := a[rel]
		inB, okB := b[rel]
		switch {
		case !okB:
			report = append(report, fmt.Sprintf("%s: missing from B (%s)", rel, inA))
		case !okA:
			report = append(report, fmt.Sprintf("%s: extra in B (%s)", rel, inB))
		case inA != inB:
			report = append(report, fmt.Sprintf("%s: differs\n  A: %s\n  B: %s", rel, inA, inB))
		}
	}
	if report != nil {
		assert.Fail(tb, "capture trees differ", "A: %s\nB: %s\n%s", dirA, dirB, strings.Join(report, "\n"))
	}
}

// describeTree maps each path under root, other than root itself, to its kind
// and, for a regular file, its SHA-256 digest.
func describeTree(dir string) (map[string]string, error) {
	root, err := resolveDir(dir)
	if err != nil {
		return nil, fmt.Errorf("capturecheck: read tree %s: %w", dir, err)
	}
	tree := make(map[string]string)
	err = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == root {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		var description string
		switch mode := entry.Type(); {
		case mode.IsDir():
			description = "directory"
		case mode&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			description = "symlink to " + filepath.ToSlash(target)
		case mode.IsRegular():
			digest, err := fileDigest(path)
			if err != nil {
				return err
			}
			description = "sha256 " + digest
		default:
			description = "file of type " + mode.String()
		}
		tree[filepath.ToSlash(rel)] = description
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("capturecheck: read tree %s: %w", dir, err)
	}
	return tree, nil
}

func fileDigest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// resolveDir returns dir with symbolic links resolved and rejects a dir that is
// not a directory. WalkDir does not descend into a root that is a file or a
// symbolic link, so walking such a root would pass without checking anything.
func resolveDir(dir string) (string, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("%s is not a directory", dir)
	}
	return root, nil
}
