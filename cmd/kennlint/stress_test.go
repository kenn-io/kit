package main

import (
	"bytes"
	"maps"
	"os/exec"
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
	// Go starts a background process that writes telemetry under the user config
	// directory, which can race the removal of the temporary home.
	out, err := exec.CommandContext(t.Context(), "go", "telemetry", "off").CombinedOutput()
	require.NoError(t, err, "%s", out)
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

func TestStressFails(t *testing.T) {
	for _, tt := range []struct {
		name, file, source string
		args, want         []string
	}{
		{
			name: "occasionally",
			file: "flaky_test.go",
			source: `package fixture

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
`,
			want: []string{"--- FAIL: TestFlaky", "-test.shuffle", ".: failed on run 3"},
		},
		{
			name: "exits zero",
			file: "exit_test.go",
			source: `package fixture

import (
	"os"
	"testing"
)

func TestExit(t *testing.T) { os.Exit(0) }
`,
			want: []string{".: failed on run 1"},
		},
		{
			// The child holds the test's stdout open, then exits on its own.
			name: "leaves a child running",
			file: "child_test.go",
			source: `package fixture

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
	// Windows can't delete a live process's working directory.
	cmd.Dir = os.TempDir()
	cmd.Env = append(os.Environ(), "STRESS_CHILD=1")
	cmd.Stdout = os.Stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
}
`,
			args: []string{"-cap", "1ns"},
			want: []string{"WaitDelay expired"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			repo := newStressRepo(t, nil)
			commitStressFiles(repo, map[string]string{tt.file: tt.source})

			var stdout, stderr bytes.Buffer
			code := runCLI(append([]string{"stress", "-base", "HEAD~1"}, tt.args...), &stdout, &stderr)
			assert.Equal(t, 1, code, stderr.String())
			for _, want := range tt.want {
				assert.Contains(t, stdout.String(), want)
			}
		})
	}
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
		{
			name:  "testdata and excluded by tag",
			write: map[string]string{"testdata/new_test.go": added, "new_test.go": "//go:build never\n\n" + added},
			want:  "skipping new_test.go" + skipped + none,
		},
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
	assert.Contains(t, stdout.String(), "one: passed 1 run; no time for another within the 1ns cap\n")
	assert.Contains(t, stdout.String(), "two: passed 1 run; no time for another within the 1ns cap\n")
}

func TestStressSkipsRunThatWouldPassCap(t *testing.T) {
	// One run takes more than half the cap, so a second can't fit.
	const source = "package fixture\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nfunc TestSlow(t *testing.T) { time.Sleep(2 * time.Second) }\n"
	repo := newStressRepo(t, nil)
	commitStressFiles(repo, map[string]string{"slow_test.go": source})

	var stdout, stderr bytes.Buffer
	failed, err := runStress(t.Context(), []string{"-base", "HEAD~1", "-cap", "3s"}, &stdout, &stderr)
	require.NoError(t, err)
	assert.Zero(t, failed, stderr.String())
	assert.Contains(t, stdout.String(), ".: passed 1 run; no time for another within the 3s cap\n")
}
