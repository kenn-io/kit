package main

import (
	"bytes"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gittest "go.kenn.io/kit/git/test"
)

// newStressRepo commits a small module holding files and makes it the working
// directory.
func newStressRepo(t *testing.T, files map[string]string) *gittest.Repo {
	t.Helper()
	// Keep the real Go caches when HOME moves.
	for _, name := range []string{"GOCACHE", "GOPATH", "GOMODCACHE"} {
		out, err := exec.CommandContext(t.Context(), "go", "env", name).Output()
		require.NoError(t, err)
		t.Setenv(name, strings.TrimSpace(string(out)))
	}
	isolateFrontmatterGit(t)
	repo := gittest.NewRepoWithCommit(t)
	t.Chdir(repo.Root)
	repo.WriteFile("go.mod", "module example.test/fixture\n\ngo 1.24\n")
	for name, content := range files {
		repo.WriteFile(name, content)
	}
	repo.Run("add", ".")
	repo.Run("commit", "-m", "fixture")
	return repo
}

func commitStressFiles(repo *gittest.Repo, files map[string]string) {
	for name, content := range files {
		repo.WriteFile(name, content)
	}
	repo.Run("add", ".")
	repo.Run("commit", "-m", "change")
}

func TestStressFailsOccasionallyFailingTest(t *testing.T) {
	repo := newStressRepo(t, nil)
	commitStressFiles(repo, map[string]string{"flaky_test.go": `package fixture

import (
	"os"
	"testing"
)

func TestFlaky(t *testing.T) {
	runs, _ := os.ReadFile("runs")
	runs = append(runs, '.')
	if err := os.WriteFile("runs", runs, 0o600); err != nil {
		t.Fatal(err)
	}
	if len(runs) == 3 {
		t.Fatal("third run")
	}
}
`})
	plain := exec.CommandContext(t.Context(), "go", "test", "-count=1", ".")
	out, err := plain.CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.NoError(t, os.Remove(filepath.Join(repo.Root, "runs")))

	var stdout, stderr bytes.Buffer
	code := runCLI([]string{"stress", "-base", "HEAD~1"}, &stdout, &stderr)
	assert.Equal(t, 1, code, stderr.String())
	assert.Contains(t, stdout.String(), "--- FAIL: TestFlaky")
	assert.Contains(t, stdout.String(), "-test.shuffle")
	assert.Contains(t, stdout.String(), ".: failed on run 3")
}

func TestStressFailsTestThatExitsZero(t *testing.T) {
	repo := newStressRepo(t, nil)
	commitStressFiles(repo, map[string]string{"exit_test.go": `package fixture

import (
	"os"
	"testing"
)

func TestExit(t *testing.T) { os.Exit(0) }
`})

	var stdout, stderr bytes.Buffer
	failed, err := runStress(t.Context(), []string{"-base", "HEAD~1"}, &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, 1, failed, stderr.String())
	assert.Contains(t, stdout.String(), ".: failed on run 1")
}

func TestStressFailsTestThatLeavesChildRunning(t *testing.T) {
	repo := newStressRepo(t, nil)
	// The child holds the test's stdout open, then exits on its own.
	commitStressFiles(repo, map[string]string{"child_test.go": `package fixture

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestChild(t *testing.T) {
	if os.Getenv("STRESS_CHILD") != "" {
		time.Sleep(10 * time.Second)
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestChild$")
	cmd.Env = append(os.Environ(), "STRESS_CHILD=1")
	cmd.Stdout = os.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
}
`})

	var stdout, stderr bytes.Buffer
	failed, err := runStress(t.Context(), []string{"-base", "HEAD~1", "-cap", "1ns"}, &stdout, &stderr)
	require.NoError(t, err)
	assert.Equal(t, 1, failed, stderr.String())
	assert.Contains(t, stdout.String(), "WaitDelay expired")
}

func TestStressSelection(t *testing.T) {
	const (
		header  = "package fixture\n\nimport \"testing\"\n\n"
		same    = "func TestSame(t *testing.T) {}\n\n"
		edited  = "func TestEdited(t *testing.T) {}\n\n"
		helper  = "func helper() int { return 1 }\n"
		added   = header + "func TestAdded(t *testing.T) {}\n"
		never   = "//go:build never\n\n" + header
		variant = "func TestVariant(t *testing.T) { t.Log(1) }\n"
		other   = "func TestVariant(t *testing.T) { t.Log(2) }\n"
		none    = "no added or edited tests to repeat\n"
		skipped = ": not built on this platform with the build tags in GOFLAGS\n"
	)
	base := header + same + edited + helper
	for _, tt := range []struct {
		name, remove string
		base, write  map[string]string
		want         string
	}{
		{name: "added", write: map[string]string{"new_test.go": added}, want: ".: repeating TestAdded\n.: passed all 30 runs\n"},
		{name: "edited", write: map[string]string{"a_test.go": header + same + "func TestEdited(t *testing.T) { t.Log() }\n\n" + helper}, want: ".: repeating TestEdited\n"},
		{name: "helper only", write: map[string]string{"a_test.go": header + same + edited + "func helper() int { return 2 }\n"}, want: none},
		{name: "renamed", remove: "a_test.go", write: map[string]string{"moved_test.go": base}, want: none},
		{name: "moved to the external package", remove: "a_test.go", write: map[string]string{"moved_test.go": "package fixture_test\n\nimport \"testing\"\n\n" + same + edited}, want: ".: repeating TestEdited TestSame\n"},
		{name: "split", write: map[string]string{"a_test.go": header + same + helper, "moved_test.go": header + edited}, want: none},
		{
			name:  "edited to match another variant",
			base:  map[string]string{"v_test.go": header + variant, "w_test.go": never + other},
			write: map[string]string{"v_test.go": header + other, "w_test.go": never + variant},
			want:  "skipping w_test.go" + skipped + ".: repeating TestVariant\n",
		},
		{name: "testdata", write: map[string]string{"testdata/new_test.go": added}, want: none},
		{name: "excluded by tag", write: map[string]string{"new_test.go": "//go:build never\n\n" + added}, want: "skipping new_test.go" + skipped + none},
	} {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{"a_test.go": base}
			maps.Copy(files, tt.base)
			repo := newStressRepo(t, files)
			if tt.remove != "" {
				repo.Run("rm", "--quiet", tt.remove)
			}
			commitStressFiles(repo, tt.write)

			var stdout, stderr bytes.Buffer
			failed, err := runStress(t.Context(), []string{"-base", "HEAD~1"}, &stdout, &stderr)
			require.NoError(t, err)
			assert.Zero(t, failed, stderr.String())
			assert.True(t, strings.HasPrefix(stdout.String(), tt.want), stdout.String())
		})
	}
}

func TestStressRunsEveryPackageOnceAfterCap(t *testing.T) {
	const source = "package fixture\n\nimport \"testing\"\n\nfunc TestAdded(t *testing.T) {}\n"
	repo := newStressRepo(t, nil)
	commitStressFiles(repo, map[string]string{"one/a_test.go": source, "two/a_test.go": source})

	var stdout, stderr bytes.Buffer
	failed, err := runStress(t.Context(), []string{"-base", "HEAD~1", "-cap", "1ns"}, &stdout, &stderr)
	require.NoError(t, err)
	assert.Zero(t, failed, stderr.String())
	assert.Contains(t, stdout.String(), "one: passed 1 run; the 1ns cap ran out\n")
	assert.Contains(t, stdout.String(), "two: passed 1 run; the 1ns cap ran out\n")
}

func TestStressRefusesCapWithoutTime(t *testing.T) {
	repo := newStressRepo(t, nil)
	commitStressFiles(repo, map[string]string{"new_test.go": "package fixture\n\nimport \"testing\"\n\nfunc TestAdded(t *testing.T) {}\n"})

	for _, limit := range []string{"-1s", "0"} {
		t.Run(limit, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			_, err := runStress(t.Context(), []string{"-base", "HEAD~1", "-cap=" + limit}, &stdout, &stderr)
			require.ErrorContains(t, err, "-cap must be more than zero")
			assert.Empty(t, stdout.String())
		})
	}
}

func TestStressRefusesUncommittedEditToSelectedFile(t *testing.T) {
	const source = "package fixture\n\nimport \"testing\"\n\nfunc TestAdded(t *testing.T) {}\n"
	repo := newStressRepo(t, nil)
	commitStressFiles(repo, map[string]string{"new_test.go": source})
	repo.WriteFile("new_test.go", source+"\n// uncommitted\n")

	var stdout, stderr bytes.Buffer
	_, err := runStress(t.Context(), []string{"-base", "HEAD~1"}, &stdout, &stderr)
	require.ErrorContains(t, err, "uncommitted changes in new_test.go")
	assert.Empty(t, stdout.String())
}
