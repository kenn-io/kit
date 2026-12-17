package capturecheck_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
	assert.Contains(t, rec.errors[0], "capture trees "+a+" and "+b+" differ")
	assert.Contains(t, rec.errors[0], ""+
		"differs: a.txt: sha256 7692c3ad3540bb803c020b3aee66cd8887123234ea0c6e7143c0add73ff431ed in "+a+
		", sha256 3fc4ccfe745870e2c0d99f71f30ff0656c8dedd41cc1d7d3d376b0dbe685e2f3 in "+b+"\n")
	assert.Contains(t, rec.errors[0], "differs: kind: directory in "+a+
		", sha256 0967115f2813a3541eaef77de9d9d5773f1c0c04314b0bbfe4ff3b3b1c55b5d5 in "+b+"\n")
	assert.Contains(t, rec.errors[0], "missing from "+b+": only-a.txt (sha256 7692c3ad3540bb803c020b3aee66cd8887123234ea0c6e7143c0add73ff431ed)\n")
	assert.Contains(t, rec.errors[0], "extra in "+b+": sub (directory)\n")
	assert.Contains(t, rec.errors[0], "extra in "+b+": sub/only-b.txt (sha256 3fc4ccfe745870e2c0d99f71f30ff0656c8dedd41cc1d7d3d376b0dbe685e2f3)")
	assert.NotContains(t, rec.errors[0], "same.txt")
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
	assert.Contains(t, rec.errors[0], "differs: link: symlink to one in "+a+", symlink to two in "+b)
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
