package main

import (
	"bytes"
	"os"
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
	repo.WriteFile("scripts/deleted.sh", "npx tool@1.4.2\n")
	repo.WriteFile(".github/workflows/ci.yml", "jobs: {}\n")
	repo.Run("add", ".")
	require.NoError(t, os.Remove("scripts/deleted.sh"))
	repo.WriteFile("untracked.sh", "npx tool@1.4.2\n")

	const message = ": tool version or checksum written in a script; add the tool to mise.toml with an exact version, run `mise lock`, and use `mise run`\n"
	var stdout, stderr bytes.Buffer
	assert.Equal(1, runCLI([]string{"script-pins"}, &stdout, &stderr))
	assert.Equal("Makefile:1:1: TOOL_VERSION=v1.4.2"+message+"scripts/a.sh:1:5: tool@1.4.2"+message, stdout.String())
	assert.Empty(stderr.String())

	stdout.Reset()
	assert.Equal(1, runCLI([]string{"script-pins", "scripts"}, &stdout, &stderr))
	assert.Equal("scripts/a.sh:1:5: tool@1.4.2"+message, stdout.String())

	stdout.Reset()
	assert.Equal(0, runCLI([]string{"script-pins", ".github"}, &stdout, &stderr))
	assert.Empty(stdout.String())

	repo.WriteFile(".github/workflows/ci.yml", "jobs: [\n")
	assert.Equal(2, runCLI([]string{"script-pins", ".github"}, &stdout, &stderr))
	assert.Contains(stderr.String(), "kennlint script-pins: .github/workflows/ci.yml:")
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
	assert.Equal("scripts/a.sh:1:1: npx: ad-hoc tool runner; add the tool to a task's `tools` in mise.toml, run `mise lock`, and call `mise run <task>`; for a package in package.json, use a package.json script\n", stdout.String())

	stdout.Reset()
	assert.Equal(0, runCLI([]string{"tool-runners", "scripts/b.sh"}, &stdout, &stderr))
	assert.Empty(stdout.String())

	repo.WriteFile("package.json", "[]\n")
	repo.Run("add", ".")
	assert.Equal(2, runCLI([]string{"tool-runners"}, &stdout, &stderr))
	assert.Contains(stderr.String(), "kennlint tool-runners: package.json:")
}
