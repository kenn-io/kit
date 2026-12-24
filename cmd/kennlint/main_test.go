package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/lint/config"
)

func TestConfigWritesThenChecksClean(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dir := t.TempDir()
	out := filepath.Join(dir, ".golangci.yml")
	overlay := filepath.Join(dir, ".golangci.overlay.yml")
	require.NoError(os.WriteFile(overlay, []byte("run:\n  timeout: 3m\n"), 0o644))

	var stdout, stderr bytes.Buffer
	require.NoError(runConfig([]string{"-overlay", overlay, "-out", out}, &stdout, &stderr))
	assert.Equal("wrote "+out+"\n", stdout.String())

	written, err := os.ReadFile(out)
	require.NoError(err)
	assert.Contains(string(written), "timeout: 3m")
	assert.True(bytes.HasPrefix(written, []byte(config.Header)))

	assert.NoError(runConfig([]string{"-overlay", overlay, "-out", out, "-check"}, &stdout, &stderr))
}

func TestConfigCheckAcceptsCRLFCheckout(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(dir, ".golangci.yml")
	args := []string{"-overlay", filepath.Join(dir, "missing.yml"), "-out", out}
	require.NoError(t, runConfig(args, &bytes.Buffer{}, &bytes.Buffer{}))
	data, err := os.ReadFile(out)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(out, bytes.ReplaceAll(data, []byte("\n"), []byte("\r\n")), 0o644))

	require.NoError(t, runConfig(append(args, "-check"), &bytes.Buffer{}, &bytes.Buffer{}))
}

func TestConfigCheckReportsDrift(t *testing.T) {
	assert := assert.New(t)
	dir := t.TempDir()
	out := filepath.Join(dir, ".golangci.yml")
	require.NoError(t, os.WriteFile(out, []byte("version: \"2\"\n"), 0o644))

	err := runConfig([]string{"-overlay", filepath.Join(dir, "missing.yml"), "-out", out, "-check"}, &bytes.Buffer{}, &bytes.Buffer{})
	require.ErrorIs(t, err, errDrift)
	assert.ErrorContains(err, "kennlint config")
}

func TestConfigMissingOverlayRendersCanonical(t *testing.T) {
	var stdout bytes.Buffer
	dir := t.TempDir()
	require.NoError(t, runConfig([]string{"-overlay", filepath.Join(dir, "absent.yml"), "-out", "-"}, &stdout, &bytes.Buffer{}))
	want, err := config.Render(nil)
	require.NoError(t, err)
	assert.Equal(t, string(want), stdout.String())
}

func TestConfigRejectsPositionalArguments(t *testing.T) {
	err := runConfig([]string{"extra"}, &bytes.Buffer{}, &bytes.Buffer{})
	assert.ErrorContains(t, err, "unexpected arguments")
}

func TestSQLReportsCheckConstraintsInSQLFiles(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dir := t.TempDir()
	require.NoError(os.MkdirAll(filepath.Join(dir, "migrations"), 0o755))
	require.NoError(os.WriteFile(filepath.Join(dir, "migrations", "0001_init.up.sql"),
		[]byte("CREATE TABLE jobs (\n  status TEXT CHECK (status IN ('a', 'b')),\n  n INTEGER CHECK (n > 0)\n);\n"), 0o644))
	require.NoError(os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("CHECK (x IN ('ignored'))"), 0o644))

	var stdout bytes.Buffer
	n, err := runSQL([]string{dir}, &stdout)
	require.NoError(err)
	assert.Equal(2, n)
	assert.Contains(stdout.String(), "migrations/0001_init.up.sql:2:15: CHECK constraint on status locks")
	assert.Contains(stdout.String(), "migrations/0001_init.up.sql:3:13: CHECK constraint on n locks")

	stdout.Reset()
	n, err = runSQL([]string{filepath.Join(dir, "missing")}, &stdout)
	require.Error(err)
	assert.Zero(n)
}

func TestBenchfilesSkipsGeneratedDirsOnWalkAndScansExplicitPaths(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dir := t.TempDir()

	badPy := []byte("import time\ndef test_slow():\n    s = time.monotonic()\n    assert time.monotonic() - s < 1.0\n")
	badRs := []byte("#[test]\nfn slow(s: Instant) {\n    assert!(s.elapsed() < Duration::from_secs(1));\n}\n")
	badSwift := []byte("@Test func slow() {\n    let s = ContinuousClock.now\n    #expect(ContinuousClock.now - s < .seconds(1))\n}\n")

	for _, rel := range []struct {
		path string
		body []byte
	}{
		{"src/test_app.py", badPy},
		{".venv/lib/test_dep.py", badPy},
		{".worktrees/branch/test_wt.py", badPy},
		{".claude/worktrees/agent/test_claude.py", badPy},
		{".t3/worktrees/thread/test_t3.py", badPy},
		{"target/debug/lib.rs", badRs},
		{".build/checkouts/AppTests.swift", badSwift},
	} {
		full := filepath.Join(dir, rel.path)
		require.NoError(os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(os.WriteFile(full, rel.body, 0o644))
	}

	var stdout bytes.Buffer
	n, err := runBenchfiles([]string{dir}, &stdout)
	require.NoError(err)
	assert.Equal(1, n)
	assert.Contains(stdout.String(), "src/test_app.py:4: wall-clock-assertion")
	assert.NotContains(stdout.String(), ".venv/")
	assert.NotContains(stdout.String(), ".worktrees/")
	assert.NotContains(stdout.String(), ".claude/")
	assert.NotContains(stdout.String(), ".t3/")
	assert.NotContains(stdout.String(), "target/")
	assert.NotContains(stdout.String(), ".build/")

	// Explicitly naming a skipped directory or file inside it still scans it.
	stdout.Reset()
	n, err = runBenchfiles([]string{filepath.Join(dir, ".venv")}, &stdout)
	require.NoError(err)
	assert.Equal(1, n)
	assert.Contains(stdout.String(), ".venv/lib/test_dep.py:4: wall-clock-assertion")
}

func TestRunAnalyzersAddsOptionalChecksOnlyOnRequest(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		optional bool
		rest     []string
	}{
		{name: "default", args: []string{"./..."}, rest: []string{"./..."}},
		{name: "single dash", args: []string{"-optional", "-errcollapse", "./..."}, optional: true, rest: []string{"-errcollapse", "./..."}},
		{name: "double dash", args: []string{"--optional", "./..."}, optional: true, rest: []string{"./..."}},
		// multichecker owns later flags and rejects this one itself.
		{name: "not first", args: []string{"-errtext", "-optional"}, rest: []string{"-errtext", "-optional"}},
		{name: "no arguments"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			analyzers, rest := runAnalyzers(tc.args)
			var names []string
			for _, a := range analyzers {
				names = append(names, a.Name)
			}
			assert.Equal(t, tc.rest, rest)
			assert.Contains(t, names, "errtext")
			for _, name := range []string{"cleanuporder", "compatmarker", "detachedctx", "errcollapse", "literaltimeout", "logdrop", "packagesize"} {
				if tc.optional {
					assert.Contains(t, names, name)
				} else {
					assert.NotContains(t, names, name)
				}
			}
		})
	}
}

func TestRunConfigRefusesSymlinkOutput(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.yml")
	require.NoError(t, os.WriteFile(outside, []byte("keep\n"), 0o600))
	link := filepath.Join(dir, ".golangci.yml")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	var stdout, stderr bytes.Buffer
	err := runConfig([]string{"-overlay", filepath.Join(dir, "missing.yml"), "-out", link}, &stdout, &stderr)
	require.Error(t, err)
	data, readErr := os.ReadFile(outside)
	require.NoError(t, readErr)
	assert.Equal(t, "keep\n", string(data))
}

const installerSettings = "name: sample\nrepo: example/sample\nurl: https://example.org\n"

func TestInstallScriptsProtectsSettings(t *testing.T) {
	for _, name := range []string{"install.sh", "install.ps1"} {
		dir := t.TempDir()
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(installerSettings), 0o600))
		var stdout, stderr bytes.Buffer
		require.NotZero(t, runCLI([]string{"install-scripts", "-config", path}, &stdout, &stderr))
		assert.Contains(t, stderr.String(), "conflicts")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, installerSettings, string(data))
		files, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Len(t, files, 1)
	}
}

func TestInstallScriptsCheckReportsDrift(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "install.yml")
	require.NoError(t, os.WriteFile(path, []byte(installerSettings), 0o600))
	args := []string{"install-scripts", "-config", path}
	var stdout, stderr bytes.Buffer
	require.Equal(t, 0, runCLI(args, &stdout, &stderr), stderr.String())
	args = append(args, "-check")
	convert := func(name string) {
		t.Helper()
		file := filepath.Join(dir, name)
		data, err := os.ReadFile(file)
		require.NoError(t, err)
		require.NotEmpty(t, data)
		require.NoError(t, os.WriteFile(file, bytes.ReplaceAll(data, []byte("\n"), []byte("\r\n")), 0o600))
	}
	ps := filepath.Join(dir, "install.ps1")
	require.NoError(t, os.WriteFile(ps, []byte("stale"), 0o600))
	assert.Equal(t, 1, runCLI(args, &stdout, &stderr))
	assert.Contains(t, stderr.String(), "install.ps1")
	stderr.Reset()
	require.Equal(t, 0, runCLI(args[:len(args)-1], &stdout, &stderr), stderr.String())
	convert("install.ps1")
	require.Equal(t, 0, runCLI(args, &stdout, &stderr), stderr.String())
	convert("install.sh")
	assert.Equal(t, 1, runCLI(args, &stdout, &stderr))
	assert.Contains(t, stderr.String(), "install.sh")
}
