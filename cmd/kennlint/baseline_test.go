package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"go.kenn.io/kit/lint/baseline"
)

func TestBaselineLifecycle(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "debt.yml")
	report := filepath.Join(dir, "findings.json")
	overlay := filepath.Join(dir, "overlay.yml")
	require.NoError(os.WriteFile(overlay, []byte("baseline: debt.yml\n"), 0o600))
	render := []string{"-overlay", overlay, "-out", "-"}
	var config bytes.Buffer
	require.ErrorIs(runConfig(render, &config, io.Discard), os.ErrNotExist)
	require.NoError(runConfig(append(render, "-no-baseline"), &config, io.Discard))
	assert.NotContains(config.String(), "baseline:")

	const issue = `{"FromLinter":"kennlint","Text":"deadlinetest: wait (5s)","Pos":{"Filename":"a+b/test.go","Line":2},"SourceLines":["before","  wait()"],"LineRange":{"From":1}}`
	const external = `{"FromLinter":"external/style","Pos":{"Filename":"web/a.css"}}`
	const sibling = `{"FromLinter":"kennlint","Text":"sleeptest: sleep","Pos":{"Filename":"a+b/test.go"}}`
	writeIssues := func(issues ...string) {
		t.Helper()
		require.NoError(os.WriteFile(report, []byte(`{"Issues":[`+strings.Join(issues, ",")+`]}`), 0o600))
	}
	writeIssues(issue, external, sibling)
	generate := []string{"generate", "-file", file, "-rule", "kennlint/deadlinetest", report}
	check := []string{"check", "-file", file, report}
	require.NoError(runBaseline(generate, io.Discard))
	require.ErrorContains(runBaseline(generate, io.Discard), "already has a baseline")
	generate[4] = "external/style"
	require.NoError(runBaseline(generate, io.Discard))
	require.NoError(runBaseline(check, io.Discard))
	saved, err := os.ReadFile(file)
	require.NoError(err)
	f, err := baseline.Parse(saved)
	require.NoError(err)
	assert.Equal(baseline.File{"kennlint/deadlinetest": {{Path: "a+b/test.go", Text: "wait (5s)", Source: "  wait()"}}, "external/style": {{Path: "web/a.css"}}}, f)

	config.Reset()
	require.NoError(runConfig(render, &config, io.Discard))
	var result struct {
		Linters struct {
			Exclusions struct{ Rules []map[string]any }
		}
	}
	require.NoError(yaml.Unmarshal(config.Bytes(), &result))
	rules := result.Linters.Exclusions.Rules
	assert.Equal(map[string]any{"linters": []any{"kennlint"}, "path": `^a\+b/test\.go$`, "source": `^  wait\(\)$`, "text": `^deadlinetest: wait \(5s\)$`}, rules[len(rules)-1])
	assert.NotContains(config.String(), "external/style")

	writeIssues(issue, issue, external)
	require.ErrorContains(runBaseline(check, io.Discard), "new kennlint/deadlinetest")
	writeIssues(external)
	require.ErrorContains(runBaseline(check, io.Discard), "stale kennlint/deadlinetest")
	old := filepath.Join(dir, "previous.yml")
	require.NoError(os.WriteFile(old, saved, 0o600))
	f["kennlint/deadlinetest"] = nil
	cleaned, err := yaml.Marshal(f)
	require.NoError(err)
	require.NoError(os.WriteFile(file, cleaned, 0o600))
	require.NoError(runBaseline([]string{"check", "-file", file, "-previous", old, report}, io.Discard))
	require.NoError(os.WriteFile(old, cleaned, 0o600))
	require.NoError(os.WriteFile(file, saved, 0o600))
	writeIssues(issue, external)
	require.ErrorContains(runBaseline([]string{"check", "-file", file, "-previous", old, report}, io.Discard), "baseline grew")

	// Refreshing selectors after re-indentation keeps count unchanged and passes -previous.
	require.NoError(os.WriteFile(old, saved, 0o600))
	const indented = `{"FromLinter":"kennlint","Text":"deadlinetest: wait (5s)","Pos":{"Filename":"a+b/test.go","Line":2},"SourceLines":["before","    wait()"],"LineRange":{"From":1}}`
	writeIssues(indented, external)
	require.NoError(runBaseline([]string{"generate", "-refresh", "-file", file, "-rule", "kennlint/deadlinetest", report}, io.Discard))
	require.NoError(runBaseline([]string{"check", "-file", file, "-previous", old, report}, io.Discard))
	writeIssues(indented, indented, external)
	require.ErrorContains(runBaseline([]string{"generate", "-refresh", "-file", file, "-rule", "kennlint/deadlinetest", report}, io.Discard), "baseline grew")
}
