package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWorkflowsSubcommands(t *testing.T) {
	for _, subcmd := range []string{"workflows", "workflow-retries"} {
		t.Run(subcmd, func(t *testing.T) {
			t.Chdir(t.TempDir())
			workflowFile := filepath.Join(".github", "workflows", "ci.yml")
			actionFile := filepath.Join(".github", "actions", "helper", "action.yml")
			extraWorkflow := filepath.Join("extra", "release.yml")
			require.NoError(t, os.MkdirAll(filepath.Dir(workflowFile), 0o700))
			require.NoError(t, os.MkdirAll(filepath.Dir(actionFile), 0o700))
			require.NoError(t, os.MkdirAll(filepath.Dir(extraWorkflow), 0o700))
			require.NoError(t, os.WriteFile(actionFile, []byte("name: Helper\nruns:\n  using: composite\n  steps:\n    - shell: bash\n      run: echo pull_request_target\n"), 0o600))

			// Clean workflow tree exits 0 with no output, even when an outside file has findings.
			require.NoError(t, os.WriteFile(workflowFile, []byte("on: pull_request\njobs:\n  test:\n    steps:\n      - run: go test ./...\n"), 0o600))
			require.NoError(t, os.WriteFile(extraWorkflow, []byte("on: pull_request_target\njobs:\n  release:\n    steps:\n      - run: echo ok\n"), 0o600))
			var stdout, stderr bytes.Buffer
			code := runCLI([]string{subcmd}, &stdout, &stderr)
			assert.Equal(t, 0, code)
			assert.Empty(t, stdout.String())
			assert.Empty(t, stderr.String())

			// Default scan (.github) reports both forbidden triggers and missing retries.
			require.NoError(t, os.WriteFile(workflowFile, []byte("on:\n  pull_request_target:\njobs:\n  test:\n    steps:\n      - name: Download\n        shell: bash\n        run: npm ci\n"), 0o600))
			code = runCLI([]string{subcmd}, &stdout, &stderr)
			assert.Equal(t, 1, code)
			assert.Empty(t, stderr.String())
			assert.Equal(t,
				filepath.ToSlash(workflowFile)+":2:3: pull_request_target: forbidden workflow trigger; use pull_request\n"+
					filepath.ToSlash(workflowFile)+":8:14: job test, step Download: npm: wrap in kit-retry\n",
				stdout.String(),
			)

			// Explicit file arguments scan only the supplied paths (as invoked by prek hooks).
			stdout.Reset()
			stderr.Reset()
			code = runCLI([]string{subcmd, extraWorkflow, actionFile}, &stdout, &stderr)
			assert.Equal(t, 1, code)
			assert.Empty(t, stderr.String())
			assert.Equal(t,
				filepath.ToSlash(extraWorkflow)+":1:5: pull_request_target: forbidden workflow trigger; use pull_request\n",
				stdout.String(),
			)

			// Invalid YAML exits 2 with no findings on stdout.
			stdout.Reset()
			stderr.Reset()
			require.NoError(t, os.WriteFile(workflowFile, []byte("jobs: ["), 0o600))
			code = runCLI([]string{subcmd, ".github"}, &stdout, &stderr)
			assert.Equal(t, 2, code)
			assert.Empty(t, stdout.String())
			assert.Contains(t, stderr.String(), "kennlint "+subcmd+":")
			assert.Contains(t, stderr.String(), "ci.yml")
		})
	}
}
