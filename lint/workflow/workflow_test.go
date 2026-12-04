package workflow

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScanForbiddenPullRequestTarget(t *testing.T) {
	const wantMsg = "pull_request_target: forbidden workflow trigger; use pull_request"

	for _, tt := range []struct {
		name string
		src  string
		want []Finding
	}{
		{
			name: "scalar unquoted",
			src:  "on: pull_request_target\njobs:\n  test:\n    runs-on: ubuntu-latest\n",
			want: []Finding{{Line: 1, Column: 5, Message: wantMsg}},
		},
		{
			name: "scalar double quoted",
			src:  "on: \"pull_request_target\"\njobs: {}\n",
			want: []Finding{{Line: 1, Column: 5, Message: wantMsg}},
		},
		{
			name: "scalar single quoted",
			src:  "on: 'pull_request_target'\njobs: {}\n",
			want: []Finding{{Line: 1, Column: 5, Message: wantMsg}},
		},
		{
			name: "double quoted on key with scalar",
			src:  "\"on\": pull_request_target\njobs: {}\n",
			want: []Finding{{Line: 1, Column: 7, Message: wantMsg}},
		},
		{
			name: "single quoted on key with scalar",
			src:  "'on': pull_request_target\njobs: {}\n",
			want: []Finding{{Line: 1, Column: 7, Message: wantMsg}},
		},
		{
			name: "flow sequence",
			src:  "on: [push, pull_request_target]\njobs: {}\n",
			want: []Finding{{Line: 1, Column: 12, Message: wantMsg}},
		},
		{
			name: "block sequence",
			src:  "on:\n  - push\n  - pull_request_target\njobs: {}\n",
			want: []Finding{{Line: 3, Column: 5, Message: wantMsg}},
		},
		{
			name: "quoted on key with block sequence",
			src:  "'on':\n  - push\n  - \"pull_request_target\"\njobs: {}\n",
			want: []Finding{{Line: 3, Column: 5, Message: wantMsg}},
		},
		{
			name: "mapping with empty value",
			src:  "on:\n  pull_request_target:\njobs: {}\n",
			want: []Finding{{Line: 2, Column: 3, Message: wantMsg}},
		},
		{
			name: "mapping with null value",
			src:  "on:\n  pull_request_target: null\njobs: {}\n",
			want: []Finding{{Line: 2, Column: 3, Message: wantMsg}},
		},
		{
			name: "flow mapping",
			src:  "on: { push: {}, pull_request_target: {} }\njobs: {}\n",
			want: []Finding{{Line: 1, Column: 17, Message: wantMsg}},
		},
		{
			name: "mapping with nested types branches paths",
			src: "name: PR\n" +
				"\"on\":\n" +
				"  push:\n" +
				"    branches: [main]\n" +
				"  pull_request_target:\n" +
				"    types: [opened, synchronize]\n" +
				"    branches: [main]\n" +
				"    paths: ['**.go']\n" +
				"jobs:\n" +
				"  test:\n" +
				"    runs-on: ubuntu-latest\n",
			want: []Finding{{Line: 5, Column: 3, Message: wantMsg}},
		},
		{
			name: "quoted on and quoted mapping key",
			src:  "\"on\":\n  \"pull_request_target\":\n    types: [opened]\njobs: {}\n",
			want: []Finding{{Line: 2, Column: 3, Message: wantMsg}},
		},
		{
			name: "mapping value alias inside on",
			src: "on:\n" +
				"  pull_request: &pr_cfg\n" +
				"    branches: [main]\n" +
				"  pull_request_target: *pr_cfg\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 4, Column: 3, Message: wantMsg}},
		},
		{
			name: "anchor directly on trigger mapping",
			src: "on: &triggers\n" +
				"  pull_request_target:\n" +
				"    types: [opened]\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 2, Column: 3, Message: wantMsg}},
		},
		{
			name: "mapping alias for on",
			src: "x-triggers: &triggers\n" +
				"  pull_request_target:\n" +
				"    types: [opened]\n" +
				"on: *triggers\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 2, Column: 3, Message: wantMsg}},
		},
		{
			name: "scalar alias for on",
			src: "x-event: &evt pull_request_target\n" +
				"on: *evt\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 1, Column: 10, Message: wantMsg}},
		},
		{
			name: "sequence element alias",
			src: "x-event: &evt pull_request_target\n" +
				"on:\n" +
				"  - push\n" +
				"  - *evt\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 1, Column: 10, Message: wantMsg}},
		},
		{
			name: "mapping merge key",
			src: "x-triggers: &triggers\n" +
				"  pull_request_target:\n" +
				"    branches: [main]\n" +
				"on:\n" +
				"  <<: *triggers\n" +
				"  push:\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 2, Column: 3, Message: wantMsg}},
		},
		{
			name: "mapping merge key sequence",
			src: "x-a: &a\n" +
				"  push:\n" +
				"x-b: &b\n" +
				"  pull_request_target:\n" +
				"on:\n" +
				"  <<: [*a, *b]\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 4, Column: 3, Message: wantMsg}},
		},
		{
			name: "mapping key alias",
			src: "x-key: &k pull_request_target\n" +
				"on:\n" +
				"  *k:\n" +
				"    types: [opened]\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 1, Column: 8, Message: wantMsg}},
		},
		{
			name: "duplicate alias references report once per node",
			src: "x-event: &evt pull_request_target\n" +
				"on: [*evt, *evt]\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 1, Column: 10, Message: wantMsg}},
		},
		{
			name: "explicit trigger overrides merged trigger without duplicate",
			src: "x-triggers: &triggers\n" +
				"  pull_request_target:\n" +
				"    types: [opened]\n" +
				"on:\n" +
				"  <<: *triggers\n" +
				"  pull_request_target:\n" +
				"    branches: [main]\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 6, Column: 3, Message: wantMsg}},
		},
		{
			name: "anchor directly on scalar value",
			src:  "on: &t pull_request_target\njobs: {}\n",
			want: []Finding{{Line: 1, Column: 5, Message: wantMsg}},
		},
		{
			name: "case variants for on, jobs, and trigger",
			src:  "On: Pull_Request_Target\nJobs: {}\n",
			want: []Finding{{Line: 1, Column: 5, Message: wantMsg}},
		},
		{
			name: "case variants in mapping key",
			src:  "ON:\n  PULL_REQUEST_TARGET:\nJOBS: {}\n",
			want: []Finding{{Line: 2, Column: 3, Message: wantMsg}},
		},
		{
			name: "padded scalar in sequence",
			src:  "on: [\"pull_request_target \"]\njobs: {}\n",
			want: []Finding{{Line: 1, Column: 6, Message: wantMsg}},
		},
		{
			name: "literal block scalar with trailing newline",
			src:  "on: |\n  pull_request_target\njobs: {}\n",
			want: []Finding{{Line: 1, Column: 5, Message: wantMsg}},
		},
		{
			name: "workflow with stray runs.using still checked",
			src:  "on: pull_request_target\njobs:\n  test:\n    runs-on: ubuntu-latest\nruns:\n  using: composite\n",
			want: []Finding{{Line: 1, Column: 5, Message: wantMsg}},
		},
		{
			name: "multi-document yaml with workflow in second document",
			src:  "{}\n---\non: pull_request_target\njobs: {}\n",
			want: []Finding{{Line: 3, Column: 5, Message: wantMsg}},
		},
		{
			name: "multi-document yaml with two workflows",
			src:  "on: pull_request_target\njobs: {}\n---\non:\n  pull_request_target:\njobs: {}\n",
			want: []Finding{
				{Line: 1, Column: 5, Message: wantMsg},
				{Line: 5, Column: 3, Message: wantMsg},
			},
		},
		{
			name: "different case key does not override merged key",
			src: "x-base: &base\n" +
				"  on: pull_request_target\n" +
				"<<: *base\n" +
				"On: push\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 2, Column: 7, Message: wantMsg}},
		},
		{
			name: "self-referential merge cycle terminates and reports trigger",
			src: "on: &a\n" +
				"  <<: *a\n" +
				"  pull_request_target:\n" +
				"jobs: {}\n",
			want: []Finding{{Line: 3, Column: 3, Message: wantMsg}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings, err := Scan([]byte(tt.src))
			require.NoError(t, err)
			assert.Equal(t, tt.want, findings)
		})
	}
}

func TestScanAllowedAndNonWorkflow(t *testing.T) {
	for _, tt := range []struct {
		name string
		src  string
	}{
		{
			name: "pull_request scalar",
			src:  "on: pull_request\njobs: {}\n",
		},
		{
			name: "pull_request sequence",
			src:  "on: [push, pull_request]\njobs: {}\n",
		},
		{
			name: "pull_request mapping with branch named pull_request_target",
			src: "on:\n" +
				"  pull_request:\n" +
				"    branches: [pull_request_target]\n" +
				"    paths: [pull_request_target]\n" +
				"jobs: {}\n",
		},
		{
			name: "workflow_dispatch input named pull_request_target",
			src: "on:\n" +
				"  workflow_dispatch:\n" +
				"    inputs:\n" +
				"      pull_request_target:\n" +
				"        description: test\n" +
				"jobs: {}\n",
		},
		{
			name: "comments, workflow name, job name, and step script",
			src: "# Never use pull_request_target in public repos.\n" +
				"name: pull_request_target\n" +
				"on:\n" +
				"  # pull_request_target:\n" +
				"  pull_request:\n" +
				"jobs:\n" +
				"  pull_request_target:\n" +
				"    name: check pull_request_target\n" +
				"    runs-on: ubuntu-latest\n" +
				"    steps:\n" +
				"      - name: mention pull_request_target\n" +
				"        run: |\n" +
				"          echo pull_request_target\n",
		},
		{
			name: "unused anchor containing pull_request_target",
			src: "x-unused: &unused pull_request_target\n" +
				"on: push\n" +
				"jobs: {}\n",
		},
		{
			name: "explicit on overrides merged on at root",
			src: "x-base: &base\n" +
				"  on: pull_request_target\n" +
				"<<: *base\n" +
				"on: push\n" +
				"jobs: {}\n",
		},
		{
			name: "earlier merge source overrides later merge source",
			src: "x-a: &a\n" +
				"  on: push\n" +
				"x-b: &b\n" +
				"  on: pull_request_target\n" +
				"<<: [*a, *b]\n" +
				"jobs: {}\n",
		},
		{
			name: "transitive merge in earlier source overrides later merge source",
			src: "x-c: &c\n" +
				"  on: push\n" +
				"x-a: &a\n" +
				"  <<: *c\n" +
				"x-b: &b\n" +
				"  on: pull_request_target\n" +
				"<<: [*a, *b]\n" +
				"jobs: {}\n",
		},
		{
			name: "composite action",
			src: "name: My Composite Action\n" +
				"runs:\n" +
				"  using: composite\n" +
				"  steps:\n" +
				"    - shell: bash\n" +
				"      run: echo pull_request_target\n",
		},
		{
			name: "javascript action",
			src: "name: My JS Action\n" +
				"on: pull_request_target\n" +
				"runs:\n" +
				"  using: node20\n" +
				"  main: dist/index.js\n",
		},
		{
			name: "non-workflow yaml without jobs",
			src:  "on: pull_request_target\n",
		},
		{
			name: "actionlint config",
			src:  "self-hosted-runner:\n  labels:\n    - pull_request_target\n",
		},
		{
			name: "empty file",
			src:  "",
		},
		{
			name: "comments only",
			src:  "# on: pull_request_target\n",
		},
		{
			name: "top-level sequence",
			src:  "- pull_request_target\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings, err := Scan([]byte(tt.src))
			require.NoError(t, err)
			assert.Empty(t, findings)
		})
	}
}

func TestScanInvalidYAML(t *testing.T) {
	for _, tt := range []struct {
		name string
		src  string
	}{
		{
			name: "first document",
			src:  "on: [pull_request_target\n",
		},
		{
			name: "second document",
			src:  "on: pull_request_target\njobs: {}\n---\non: [pull_request_target\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings, err := Scan([]byte(tt.src))
			require.Error(t, err)
			assert.Empty(t, findings)
		})
	}
}
