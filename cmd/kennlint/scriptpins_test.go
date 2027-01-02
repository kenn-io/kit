package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gittest "go.kenn.io/kit/git/test"
)

func TestScriptPinsScansTrackedFiles(t *testing.T) {
	assert := assert.New(t)
	isolateFrontmatterGit(t)
	repo := gittest.NewRepoWithCommit(t)
	t.Chdir(repo.Root)
	repo.WriteFile("Makefile", "TOOL_VERSION := v1.4.2\n")
	repo.WriteFile("scripts/a.sh", "npx tool@1.4.2\n")
	repo.WriteFile("scripts/testdata/fixture.sh", "npx tool@1.4.2\n")
	repo.WriteFile(".vendor/a.sh", "npx tool@1.4.2\n")
	repo.WriteFile("scripts/deleted.sh", "npx tool@1.4.2\n")
	repo.WriteFile(".github/workflows/ci.yml", "jobs: {}\n")
	repo.Run("add", ".")
	require.NoError(t, os.Remove("scripts/deleted.sh"))
	repo.WriteFile("untracked.sh", "npx tool@1.4.2\n")

	const message = ": tool version or checksum written in a script; add the tool to mise.toml with an exact version, run `mise lock`, and use `mise run`; to keep it, put `# kennlint:ignore script-pins: <reason>` on the line above the command\n"
	var stdout, stderr bytes.Buffer
	assert.Equal(1, runCLI([]string{"script-pins"}, &stdout, &stderr))
	assert.Equal(".vendor/a.sh:1:5: tool@1.4.2"+message+"Makefile:1:1: TOOL_VERSION=v1.4.2"+message+"scripts/a.sh:1:5: tool@1.4.2"+message, stdout.String())
	assert.Empty(stderr.String())

	stdout.Reset()
	assert.Equal(1, runCLI([]string{"script-pins", "scripts"}, &stdout, &stderr))
	assert.Equal("scripts/a.sh:1:5: tool@1.4.2"+message, stdout.String())

	stdout.Reset()
	assert.Equal(0, runCLI([]string{"script-pins", ".github"}, &stdout, &stderr))
	assert.Empty(stdout.String())

	for _, path := range []string{"scripts/testdata", "./scripts/testdata/fixture.sh", filepath.Join(repo.Root, "scripts", "testdata")} {
		stdout.Reset()
		assert.Equal(1, runCLI([]string{"script-pins", path}, &stdout, &stderr))
		assert.Equal("scripts/testdata/fixture.sh:1:5: tool@1.4.2"+message, stdout.String())
	}

	repo.WriteFile(".github/workflows/ci.yml", "jobs: [\n")
	assert.Equal(2, runCLI([]string{"script-pins", ".github"}, &stdout, &stderr))
	assert.Contains(stderr.String(), "kennlint script-pins: .github/workflows/ci.yml:")
}

func TestScriptPinsReadsTheNamedPaths(t *testing.T) {
	assert := assert.New(t)
	isolateFrontmatterGit(t)
	repo := gittest.NewRepoWithCommit(t)
	repo.WriteFile(".github/workflows/ci.yml", "env:\n  TOOL: npx tool@1.4.2\n")
	repo.WriteFile(".github/workflows/vendor/a.sh", "npx tool@1.4.2\n")
	repo.WriteFile("package.json", `{"scripts": {"lint": "npx tool@1.4.2"}}`)
	repo.Run("add", ".")

	var stdout, stderr bytes.Buffer
	t.Chdir(repo.Root)
	assert.Equal(2, runCLI([]string{"script-pins", ".github", "missing"}, &stdout, &stderr))
	assert.Contains(stderr.String(), "script-pins: no tracked file matches \"missing\"; ")

	assert.Equal(1, runCLI([]string{"script-pins", "package.json"}, &stdout, &stderr))
	assert.Contains(stdout.String(), "; to keep it, move the command to a shell script or a mise task, because package.json has no comments; if it is still reported there, put `# kennlint:ignore script-pins: <reason>` on the line above the command\n")

	stdout.Reset()
	t.Chdir(filepath.Join(repo.Root, ".github", "workflows"))
	assert.Equal(1, runCLI([]string{"script-pins"}, &stdout, &stderr))
	assert.Regexp(`^ci\.yml:2:`, stdout.String())

	stdout.Reset()
	assert.Equal(1, runCLI([]string{"script-pins", "../workflows/vendor"}, &stdout, &stderr))
	assert.Regexp(`^vendor/a\.sh:1:`, stdout.String())
}

func TestToolRunnersScansTrackedFiles(t *testing.T) {
	assert := assert.New(t)
	isolateFrontmatterGit(t)
	repo := gittest.NewRepoWithCommit(t)
	t.Chdir(repo.Root)
	repo.WriteFile("scripts/a.sh", "npx tool\n")
	repo.WriteFile("scripts/b.sh", "mise run tool\nTOOL_VERSION=1.4.2\n")
	repo.Run("add", ".")

	var stdout, stderr bytes.Buffer
	assert.Equal(1, runCLI([]string{"tool-runners"}, &stdout, &stderr))
	assert.Equal("scripts/a.sh:1:1: npx: ad-hoc tool runner; add the tool, with an exact version, to the `tools` of a mise task that calls it by name, run `mise lock`, and use `mise run <task>`; a package.json script can call an installed package by name; to keep it, put `# kennlint:ignore tool-runners: <reason>` on the line above the command\n", stdout.String())

	stdout.Reset()
	assert.Equal(0, runCLI([]string{"tool-runners", "scripts/b.sh"}, &stdout, &stderr))
	assert.Empty(stdout.String())

	repo.WriteFile("scripts/c.sh", "uv run --with tomli x.py\n")
	repo.Run("add", ".")
	assert.Equal(1, runCLI([]string{"tool-runners", "scripts/c.sh"}, &stdout, &stderr))
	assert.Equal("scripts/c.sh:1:1: uv run --with: one-off Python package; declare it in the project or in the script's inline metadata, and use plain `uv run`; to keep it, put `# kennlint:ignore tool-runners: <reason>` on the line above the command\n", stdout.String())

	repo.WriteFile("package.json", "[]\n")
	repo.Run("add", ".")
	assert.Equal(2, runCLI([]string{"tool-runners"}, &stdout, &stderr))
	assert.Contains(stderr.String(), "kennlint tool-runners: package.json:")
}
