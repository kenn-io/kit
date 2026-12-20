package capturecheck_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/capturecheck"
)

type recordingTB struct {
	testing.TB
	errors []string
}

func (tb *recordingTB) Errorf(format string, args ...any) {
	tb.errors = append(tb.errors, fmt.Sprintf(format, args...))
}

func (tb *recordingTB) FailNow() {
	panic("comparison stopped")
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		path := filepath.Join(root, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	return root
}

func TestAssertDirsIdenticalPassesForEqualTrees(t *testing.T) {
	files := map[string]string{"a.txt": "one", "shots/b.png": "same", "shots/deep/c": ""}
	a, b := writeTree(t, files), writeTree(t, files)
	require.NoError(t, os.Mkdir(filepath.Join(a, "empty"), 0o700))
	require.NoError(t, os.Mkdir(filepath.Join(b, "empty"), 0o700))

	rec := &recordingTB{TB: t}
	capturecheck.AssertDirsIdentical(rec, a, b)
	assert.Empty(t, rec.errors)
}

func TestAssertDirsIdenticalReportsEveryDifference(t *testing.T) {
	a := writeTree(t, map[string]string{"a.txt": "one", "same.txt": "same", "only-a.txt": "one"})
	b := writeTree(t, map[string]string{"a.txt": "two", "same.txt": "same", "sub/only-b.txt": "two"})
	require.NoError(t, os.Mkdir(filepath.Join(a, "kind"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(b, "kind"), []byte("same"), 0o600))

	rec := &recordingTB{TB: t}
	capturecheck.AssertDirsIdentical(rec, a, b)

	require.Len(t, rec.errors, 1)
	assert.Contains(t, rec.errors[0], "capture trees differ")
	assert.Contains(t, reportLines(rec.errors[0]), strings.Join([]string{
		"A: " + a,
		"B: " + b,
		"a.txt: differs",
		"A: sha256 7692c3ad3540bb803c020b3aee66cd8887123234ea0c6e7143c0add73ff431ed",
		"B: sha256 3fc4ccfe745870e2c0d99f71f30ff0656c8dedd41cc1d7d3d376b0dbe685e2f3",
		"kind: differs",
		"A: directory",
		"B: sha256 0967115f2813a3541eaef77de9d9d5773f1c0c04314b0bbfe4ff3b3b1c55b5d5",
		"only-a.txt: missing from B (sha256 7692c3ad3540bb803c020b3aee66cd8887123234ea0c6e7143c0add73ff431ed)",
		"sub: extra in B (directory)",
		"sub/only-b.txt: extra in B (sha256 3fc4ccfe745870e2c0d99f71f30ff0656c8dedd41cc1d7d3d376b0dbe685e2f3)",
	}, "\n"))
	assert.NotContains(t, rec.errors[0], "same.txt")
}

// reportLines drops the indentation testify adds to each line of a failure
// message.
func reportLines(message string) string {
	lines := strings.Split(message, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	return strings.Join(lines, "\n")
}

func TestAssertDirsIdenticalComparesSymlinkTargets(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symbolic links on Windows needs a privilege test runners may lack")
	}
	a, b := t.TempDir(), t.TempDir()
	require.NoError(t, os.Symlink("one", filepath.Join(a, "link")))
	require.NoError(t, os.Symlink("two", filepath.Join(b, "link")))

	rec := &recordingTB{TB: t}
	capturecheck.AssertDirsIdentical(rec, a, b)

	require.Len(t, rec.errors, 1)
	assert.Contains(t, reportLines(rec.errors[0]), "link: differs\nA: symlink to one\nB: symlink to two")
}

func TestAssertDirsIdenticalStopsOnARootThatIsNotADirectory(t *testing.T) {
	dir := writeTree(t, map[string]string{"shot.png": "same"})
	file := filepath.Join(dir, "shot.png")

	rec := &recordingTB{TB: t}
	assert.PanicsWithValue(t, "comparison stopped", func() {
		capturecheck.AssertDirsIdentical(rec, file, dir)
	})
	require.Len(t, rec.errors, 1)
	assert.Contains(t, rec.errors[0], file+" is not a directory")
}

func TestAssertDirsIdenticalFollowsASymlinkRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symbolic links on Windows needs a privilege test runners may lack")
	}
	files := map[string]string{"shot.png": "same", "sub/log.txt": "one"}
	a, b := writeTree(t, files), writeTree(t, files)
	link := filepath.Join(t.TempDir(), "latest")
	require.NoError(t, os.Symlink(b, link))

	for _, root := range []string{link, link + string(filepath.Separator)} {
		rec := &recordingTB{TB: t}
		capturecheck.AssertDirsIdentical(rec, a, root)
		assert.Empty(t, rec.errors, root)
	}

	require.NoError(t, os.WriteFile(filepath.Join(b, "sub", "log.txt"), []byte("two"), 0o600))
	rec := &recordingTB{TB: t}
	capturecheck.AssertDirsIdentical(rec, a, link)
	require.Len(t, rec.errors, 1)
	assert.Contains(t, reportLines(rec.errors[0]), "sub/log.txt: differs")
}
