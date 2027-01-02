package scriptpins

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const sum = "1ae72b4718729e2ccc4f1ae2c6d1e531ca8467800e0546e9130b3886023a60ab"

func texts(findings []Finding) []string {
	var out []string
	for _, f := range findings {
		out = append(out, f.Text)
	}
	return out
}

func TestScanCommands(t *testing.T) {
	for _, tt := range []struct {
		name, src string
		want      []string
	}{
		{"shell assignment", "MINIKUBE_VERSION=1.39.0", []string{"MINIKUBE_VERSION=1.39.0"}},
		{"quoted lowercase assignment", `readonly uv_version="0.13.4"`, []string{"uv_version=0.13.4"}},
		{"assignment default", `TOOL_VERSION="${TOOL_VERSION:-19.1.1-ce.0}"`, []string{"TOOL_VERSION=19.1.1-ce.0"}},
		{"parameter default", `curl "$base/${TOOL_VERSION:-1.4.2}" "$base/${B_VERSION-1.4.2}"`, []string{"TOOL_VERSION=1.4.2", "B_VERSION=1.4.2"}},
		{"checksum assignment", "UV_SHA256=" + sum, []string{sum}},
		{"checksum argument", "kit-download https://example.com/tool tool " + sum, []string{sum}},
		{"go run", "go run go.kenn.io/kit/cmd/kennlint@v0.38.0 config -check", []string{"go.kenn.io/kit/cmd/kennlint@v0.38.0"}},
		{"go install after flags", "GOBIN=/x go install -tags a example.com/quill@v0.7.1", []string{"example.com/quill@v0.7.1"}},
		{"npx", "npx --yes prettier@3.2.1 --check .", []string{"prettier@3.2.1"}},
		{"bunx", "bunx vercel@59.1.3 deploy", []string{"vercel@59.1.3"}},
		{"npm exec package flag", "npm exec --package=@scope/tool@2 -- tool", []string{"@scope/tool@2"}},
		{"pnpm dlx", "pnpm dlx cspell@8.1.0", []string{"cspell@8.1.0"}},
		{"npm install", "npm install -g npm@12.2.1", []string{"npm@12.2.1"}},
		{"uvx", "uvx --from fonttools==4.60.1 python3", []string{"fonttools==4.60.1"}},
		{"uvx at", "uvx ruff@0.14.1 check", []string{"ruff@0.14.1"}},
		{"uv with", "uv run --with 'polars[all]==2.0.0' x.py", []string{"polars[all]==2.0.0"}},
		{"pip", "python -m pip install cmake==4.4.5", []string{"cmake==4.4.5"}},
		{"mise exec", "mise exec node@26 -- npm ci", []string{"node@26"}},
		{"mise install backend", "mise install github:jdx/tool@1.4.2", []string{"github:jdx/tool@1.4.2"}},
		{
			"release download", `curl -fL "https://github.com/a/b/releases/download/v4.14.2/$FILE" -o x`,
			[]string{"https://github.com/a/b/releases/download/v4.14.2/$FILE"},
		},
		{
			"versioned archive", "curl -O https://nodejs.org/dist/v26.13.0/node-v26.13.0-linux-x64.tar.xz",
			[]string{"https://nodejs.org/dist/v26.13.0/node-v26.13.0-linux-x64.tar.xz"},
		},

		{"bare version", "version=2.0.1\nlocal url=$1 version=0.17.0", []string{"version=2.0.1", "version=0.17.0"}},
		{
			"every package", "npm exec --package=a@1.0.0 --package=@b/c@2.0.0 -- a; pip install d==3.0 'e==4.0' && go install x.org/f@v5.0.0 x.org/g@v6.0.0",
			[]string{"a@1.0.0", "@b/c@2.0.0", "d==3.0", "e==4.0", "x.org/f@v5.0.0", "x.org/g@v6.0.0"},
		},
		{"command after mise exec", "mise exec -- go run x.org/f@v5.0.0", []string{"x.org/f@v5.0.0"}},
		{"pseudo-version", "go run x.org/f@v0.0.0-20260808063849-8649a03c818a", []string{"x.org/f@v0.0.0-20260808063849-8649a03c818a"}},

		{"argument on two lines", "go install example.com/a@\\\nv1.0.0", []string{"example.com/a@v1.0.0"}},

		{"prerelease", "npx tool@1.2.3-rc.1", []string{"tool@1.2.3-rc.1"}},

		{"placeholders", "APP_VERSION=0.0.0-dev\nAPP_VERSION=v1.2.3\nnpx tool@1.2.3\nAPP_SHA256=" + strings.Repeat("0123456789abcdef", 4), nil},
		{"markup", `echo '<?xml version="1.0" encoding="UTF-8"?><plist version="1.0">'`, nil},
		{"file name", "tar xf TOOL_VERSION-1.4.2.tar version-1.4.2", nil},
		{"linker flag", "go build -ldflags '-X main.version=1.4.2'", nil},
		{"values from elsewhere", "TOOL_VERSION=$(mise current tool)\ngo run example.com/tool@$TOOL_VERSION\nnpx tool@latest", nil},
		{"not a tool version", "SCHEMA_VERSION=3\nAPI_VERSION=2026-01-02", nil},
		{"image digest", "docker run tool:1.4.2@sha256:" + sum, nil},
		{"program after a bare double dash", "mise exec -- ssh me@1.4.2.4", nil},
		{"next command", "npx tool; ssh me@1.4.2.4", nil},
		{"unversioned download", "curl -O https://127.0.0.1/tool.tar.gz", nil},
		{"commented out", "# go run example.com/tool@v1.4.2", nil},
		{"comment after a command", "echo hi # go run example.com/tool@v1.4.2", nil},
		{"hash in a string or a word", `echo "a # b" 'c # d' e\ #f x#y; npx tool@1.4.2`, []string{"tool@1.4.2"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings, err := Scan("install.sh", []byte(tt.src))
			require.NoError(t, err)
			assert.Equal(t, tt.want, texts(findings))
		})
	}
}

func TestScanFileKinds(t *testing.T) {
	pin := "go run example.com/tool@v1.4.2\n"
	for name, want := range map[string]int{
		"build/rules.mk": 1, "a.py": 0, "README.md": 0, "go.mod": 0, "tool": 0,
	} {
		findings, err := Scan(name, []byte(pin))
		require.NoError(t, err)
		assert.Len(t, findings, want, name)
	}
	findings, err := Scan("scripts/tool", []byte("#!/usr/bin/env bash\n"+pin))
	require.NoError(t, err)
	assert.Equal(t, []Finding{{Line: 2, Column: 8, Text: "example.com/tool@v1.4.2"}}, findings)
}

func TestScanMakefile(t *testing.T) {
	findings, err := Scan("Makefile", []byte("FASTGCL_VERSION := v0.0.6\nVERSION ?= 1.4.2\nlint:\n\tkit-retry 3 5 go run \\\n\t\texample.com/lint@v1.4.2 -x\n"))
	require.NoError(t, err)
	assert.Equal(t, []Finding{
		{Line: 1, Column: 1, Text: "FASTGCL_VERSION=v0.0.6"},
		{Line: 5, Column: 3, Text: "example.com/lint@v1.4.2"},
	}, findings)
}

func TestScanPowerShell(t *testing.T) {
	findings, err := Scan("build.ps1", []byte("$duckdbVersion = '2.0.1'\r\ngo install `\r\n  example.com/tool@v1.4.2\r\n"))
	require.NoError(t, err)
	assert.Equal(t, []Finding{
		{Line: 1, Column: 2, Text: "duckdbVersion=2.0.1"},
		{Line: 3, Column: 3, Text: "example.com/tool@v1.4.2"},
	}, findings)
}

func TestScanWorkflow(t *testing.T) {
	src := `on: push
env:
  TOOL_VERSION: 1.4.2
jobs:
  lint:
    defaults:
      run:
        shell: TOOL_VERSION=1.4.2
    steps:
      - uses: actions/checkout@v7.0.1
      - uses: example/setup@v1
        with:
          run: npx tool@1.4.2
      - run: go run example.com/a@v1.0.0
      - name: Block
        run: |
          # go run example.com/no@v1.0.0
          go run example.com/b@v1.0.0

          go run example.com/c@v1.0.0
        other: npx tool@1.4.2
        env:
          URL: https://example.com/a/releases/download/v1.4.2/x
          SUM: "` + sum + `"
      - run: >-
          go run
          example.com/d@v1.0.0
      - run: go run
          example.com/e@v1.0.0
        env:
          "QUOTED_VERSION": "1.4.2"
          run: npx tool@1.4.2
      - shell: pwsh
        run: |
          go install ` + "`" + `
            example.com/f@v1.0.0
      - run: |
          go install ` + "`tool `" + `
          example.com/no@v1.0.0
`
	findings, err := Scan(".github/workflows/ci.yml", []byte(src))
	require.NoError(t, err)
	assert.Equal(t, []Finding{
		{Line: 3, Column: 3, Text: "TOOL_VERSION=1.4.2"},
		{Line: 14, Column: 21, Text: "example.com/a@v1.0.0"},
		{Line: 18, Column: 18, Text: "example.com/b@v1.0.0"},
		{Line: 20, Column: 18, Text: "example.com/c@v1.0.0"},
		{Line: 23, Column: 16, Text: "https://example.com/a/releases/download/v1.4.2/x"},
		{Line: 24, Column: 17, Text: sum},
		{Line: 27, Column: 11, Text: "example.com/d@v1.0.0"},
		{Line: 29, Column: 11, Text: "example.com/e@v1.0.0"},
		{Line: 31, Column: 12, Text: "QUOTED_VERSION=1.4.2"},
		{Line: 32, Column: 20, Text: "tool@1.4.2"},
		{Line: 36, Column: 13, Text: "example.com/f@v1.0.0"},
	}, findings)

	findings, err = Scan("compose.yml", []byte(src))
	require.NoError(t, err)
	assert.Empty(t, findings)

	_, err = Scan(".github/workflows/ci.yml", []byte("jobs: ["))
	require.Error(t, err)
}

func TestScanWorkflowReadsTheShellOfAStep(t *testing.T) {
	const (
		// Two backticks also make a shell script.
		backtick  = "run: |\n          go install `\n            -x `\n            example.com/a@v1.0.0\n"
		backslash = "run: |\n          echo `a\n          b` && go install \\\n            example.com/a@v1.0.0\n"
	)
	for _, tt := range []struct{ name, src string }{
		{"step", "jobs:\n  a:\n    steps:\n      - shell: pwsh\n        " + backtick},
		{"job default", "jobs:\n  a:\n    defaults:\n      run:\n        shell: powershell\n    steps:\n      - " + backtick},
		{"workflow default", "defaults:\n  run:\n    shell: pwsh\njobs:\n  a:\n    steps:\n      - " + backtick},
		{"runner", "jobs:\n  a:\n    runs-on: windows-latest\n    steps:\n      - " + backtick},
		{"runner labels", "jobs:\n  a:\n    runs-on: [self-hosted, Windows]\n    steps:\n      - " + backtick},
		{"runner group", "jobs:\n  a:\n    runs-on:\n      labels: windows-x64\n    steps:\n      - " + backtick},
		{"matrix", "jobs:\n  a:\n    runs-on: ${{ matrix.os }}\n    steps:\n      - " + backtick},
		{"matrix with bash", "jobs:\n  a:\n    runs-on: ${{ matrix.os }}\n    steps:\n      - " + backslash},
		{"matrix in both", "jobs:\n  a:\n    runs-on: ${{ matrix.os }}\n    steps:\n      - run: go install example.com/a@v1.0.0\n"},
		{"unknown", "runs:\n  steps:\n    - run: |\n        go install `\n          example.com/a@v1.0.0\n"},
		{"bash on Windows", "jobs:\n  a:\n    runs-on: windows-latest\n    steps:\n      - shell: bash\n        " + backslash},
		{"bash default on Windows", "defaults:\n  run:\n    shell: bash\njobs:\n  a:\n    runs-on: windows-latest\n    steps:\n      - " + backslash},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings, err := Scan(".github/workflows/ci.yml", []byte(tt.src))
			require.NoError(t, err)
			assert.Equal(t, []string{"example.com/a@v1.0.0"}, texts(findings))
		})
	}
}

func TestScanReadsJobsWithTheNamesOfKeys(t *testing.T) {
	findings, err := Scan(".github/workflows/ci.yml", []byte(`jobs:
  env:
    steps:
      - run: npx a@1.4.2
  with:
    with:
      run: npx tool@1.4.2
    env:
      B_VERSION: 1.4.2
`))
	require.NoError(t, err)
	assert.Equal(t, []Finding{{Line: 4, Column: 18, Text: "a@1.4.2"}, {Line: 9, Column: 7, Text: "B_VERSION=1.4.2"}}, findings)
}

func TestScanSkipsTrailingComments(t *testing.T) {
	for name, src := range map[string]string{
		"a.sh":       "echo 'a # b' # go install example.com/a@v1.0.0\n",
		"a.ps1":      "Write-Host 'a # b' # go install example.com/a@v1.0.0\n<#\ngo install example.com/a@v1.0.0\n#>\n",
		"Makefile":   "# b \\\n  TOOL_VERSION=1.4.2\nA := b # TOOL_VERSION=1.4.2\nlint: # TOOL_VERSION=1.4.2\n\t@echo 'a # b' # go install example.com/a@v1.0.0\n",
		"Dockerfile": "RUN echo 'a # b' # go install example.com/a@v1.0.0\n",
	} {
		findings, err := Scan(name, []byte(src))
		require.NoError(t, err, name)
		assert.Empty(t, findings, name)
	}
	for name, src := range map[string]string{
		"a.sh":     "echo '# a' && go install example.com/a@v1.0.0 # b\n",
		"a.ps1":    "<# don't #> echo '<# a'; go install example.com/a@v1.0.0 # b\n",
		"Makefile": "lint: ; echo '# a'; go install example.com/a@v1.0.0\n",
		"rules.mk": "A := \\# go install example.com/a@v1.0.0 # b\nB := c # d\n\tx\n",
	} {
		findings, err := Scan(name, []byte(src))
		require.NoError(t, err, name)
		assert.Equal(t, []string{"example.com/a@v1.0.0"}, texts(findings), name)
	}
}

func TestScanDockerfile(t *testing.T) {
	findings, err := Scan("docs/Dockerfile", []byte(`ARG GO_VERSION=1.27.5 NODE_VERSION=26.1.0
FROM golang:${GO_VERSION}@sha256:`+sum+`
ARG TOOL_VERSION=1.4.2 TOOL_SHA256=`+sum+`
RUN apt-get update && \
    # the tool
    go install example.com/a@v1.0.0
RUN <<EOF
npm install -g b@1.0.0
EOF
ENV AFTER_VERSION=1.4.2
RUN ["go", "install", "example.com/c@v1.0.0"]
ARG GO_VERSION=1.27.4
RUN ["sh", "-c", "go install example.com/d@v1.0.0"]
RUN echo $((1 << 2)) '<<EOF'
ENV AFTER_VERSION=1.4.2
RUN ["sh", "-c", "E_VERSION=\"1.4.2\" npx f\u00401.4.2"]
RUN cat <<A && sh <<"B"
A
npx g@1.4.2
B
ENV AFTER_VERSION=1.4.2
`))
	require.NoError(t, err)
	assert.Equal(t, []Finding{
		{Line: 1, Column: 23, Text: "NODE_VERSION=26.1.0"},
		{Line: 3, Column: 5, Text: "TOOL_VERSION=1.4.2"},
		{Line: 3, Column: 36, Text: sum},
		{Line: 6, Column: 16, Text: "example.com/a@v1.0.0"},
		{Line: 8, Column: 16, Text: "b@1.0.0"},
		{Line: 11, Column: 24, Text: "example.com/c@v1.0.0"},
		{Line: 12, Column: 5, Text: "GO_VERSION=1.27.4"},
		{Line: 13, Column: 30, Text: "example.com/d@v1.0.0"},
		{Line: 16, Column: 19, Text: "E_VERSION=1.4.2"},
		{Line: 16, Column: 43, Text: "f@1.4.2"},
		{Line: 19, Column: 5, Text: "g@1.4.2"},
	}, findings)
}

func TestScanPackageScripts(t *testing.T) {
	findings, err := Scan("web/package.json", []byte(`{
	"description": "npx tool@1.4.2",
	"scripts": {
		"deploy": "bunx vercel@59.1.3 deploy",
		"render": "uvx --with \"brotli==1.2.1\" render",
		"build": "TOOL_VERSION=\"1.4.2\" ./build\nnpx tool@1.4.2"
	}, "config": "npx tool@1.4.2",
	"keywords": ["npx tool@1.4.2"]
}`))
	require.NoError(t, err)
	assert.Equal(t, []Finding{
		{Line: 4, Column: 19, Text: "vercel@59.1.3"},
		{Line: 5, Column: 27, Text: "brotli==1.2.1"},
		{Line: 6, Column: 13, Text: "TOOL_VERSION=1.4.2"},
		{Line: 6, Column: 49, Text: "tool@1.4.2"},
	}, findings)

	findings, err = Scan("package.json", []byte(`{"description": "# kennlint:ignore script-pins: text", "scripts": {"a": "npx tool@1.4.2"}}`))
	require.NoError(t, err)
	assert.Equal(t, []string{"tool@1.4.2"}, texts(findings))

	_, err = Scan("package.json", []byte(`{"scripts": `))
	require.Error(t, err)
}

func TestScanHooks(t *testing.T) {
	findings, err := Scan("prek.toml", []byte(`minimum_prek_version = "0.6.2"
[[repos.hooks]]
entry = "uvx --with mdformat-gfm==1.0.0 mdformat"
additional_dependencies = ["ruff==0.14.1"]
[[repos.hooks]]
# kennlint:ignore script-pins: formats the way the last release did
entry = "uvx black==23.1.0"
[[repos.hooks]]
entry = '''
npx prettier@3.2.1
'''
other = "npx tool@1.4.2"
`))
	require.NoError(t, err)
	assert.Equal(t, []Finding{
		{Line: 3, Column: 21, Text: "mdformat-gfm==1.0.0"},
		{Line: 10, Column: 5, Text: "prettier@3.2.1"},
	}, findings)

	findings, err = Scan(".pre-commit-config.yaml", []byte(`repos:
  - repo: local
    rev: v4.5.0
    hooks:
      - id: huma
        entry: go run go.kenn.io/kit/cmd/huma-check@v0.82.0 ./...
`))
	require.NoError(t, err)
	assert.Equal(t, []Finding{{Line: 6, Column: 23, Text: "go.kenn.io/kit/cmd/huma-check@v0.82.0"}}, findings)
}

func TestIgnoreNeedsAReasonAndCoversOneLine(t *testing.T) {
	for _, tt := range []struct {
		name, src string
		want      []string
	}{
		{"same line", "A_VERSION=1.0.0 # kennlint:ignore script-pins: old release under test\nB_VERSION=1.0.0", []string{"B_VERSION=1.0.0"}},
		{"line above", "# kennlint:ignore script-pins: old release under test\nA_VERSION=1.0.0\nB_VERSION=1.0.0", []string{"B_VERSION=1.0.0"}},
		{"above a continued command", "# kennlint:ignore script-pins: old release under test\ngo install \\\n  example.com/a@v1.0.0", nil},
		{"no reason", "A_VERSION=1.0.0 # kennlint:ignore script-pins:", []string{"A_VERSION=1.0.0"}},
		{"in quotes", "echo '# kennlint:ignore script-pins: reason'; A_VERSION=1.0.0", []string{"A_VERSION=1.0.0"}},
		{"after quotes", "echo '#'; A_VERSION=1.0.0 # kennlint:ignore script-pins: old release under test", nil},
		{"other rule", "A_VERSION=1.0.0 # kennlint:ignore benchtest: reason", []string{"A_VERSION=1.0.0"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings, err := Scan("a.sh", []byte(tt.src))
			require.NoError(t, err)
			assert.Equal(t, tt.want, texts(findings))
		})
	}
}

func TestScanRejectsMalformedConfiguration(t *testing.T) {
	for _, tt := range []struct{ file, src, want string }{
		{"mise.toml", "[tasks.a]\nrun = \n", "line 2, column 7: invalid TOML: "},
		{"prek.toml", "[[repos.hooks]\n", "line 1, column "},
		{"package.json", `{"scripts": {"a": "npx tool"`, "invalid JSON: "},
		{"package.json", `{"scripts": []}`, "scripts is not a JSON object"},
	} {
		_, err := Scan(tt.file, []byte(tt.src))
		assert.ErrorContains(t, err, tt.want, tt.file)
	}
}

func TestScanReadsPackagesWithoutScripts(t *testing.T) {
	for _, src := range []string{"", "\n", `{"scripts": null}`, "\ufeff{}"} {
		findings, err := Scan("package.json", []byte(src))
		require.NoError(t, err, "%q", src)
		assert.Empty(t, findings, "%q", src)
	}
}

func TestScanAcceptsVersionsInMise(t *testing.T) {
	findings, err := Scan("mise.toml", []byte("[tasks.a]\nrun = \"go run example.com/tool@v1.4.2\"\n"))
	require.NoError(t, err)
	assert.Empty(t, findings)
}
