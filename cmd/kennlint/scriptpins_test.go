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
