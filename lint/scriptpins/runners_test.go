package scriptpins

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScanRunnersForms(t *testing.T) {
	for _, tt := range []struct {
		name, src string
		want      []string
	}{
		{"mise exec", "mise exec -- prek run", []string{"mise exec"}},
		{"mise exec with a tool", "mise exec tool@1.4.2 -- tool", []string{"mise exec"}},
		{"mise x after an option", `mise -C "$ROOT dir" x -- tool`, []string{`mise -C "$ROOT dir" x`}},
		{"npx", "npx prettier --check .", []string{"npx"}},
		{"npx options", "npx --no-install wrangler dev\nnpx -y tool", []string{"npx", "npx"}},
		{"npm exec", "npm exec --prefix web -- playwright test", []string{"npm exec"}},
		{"npm x after an option", "npm --prefix web x tool", []string{"npm --prefix web x"}},
		{"pnpm dlx", "pnpm dlx cspell .", []string{"pnpm dlx"}},
		{"pnpx", "pnpx cspell .", []string{"pnpx"}},
		{"yarn dlx", "yarn dlx cspell .", []string{"yarn dlx"}},
		{"bunx", "bunx --bun playwright test", []string{"bunx"}},
		{"bun x", "bun x vp test", []string{"bun x"}},
		{"uvx", "uvx --from readme-renderer python", []string{"uvx"}},
		{"uv tool run", "uv tool run ruff check", []string{"uv tool run"}},
		{"pipx run", "pipx run ruff", []string{"pipx run"}},
		{"uv run with", "uv run --quiet --python 3.14 --with tomli python -B", []string{"uv run --quiet --python 3.14 --with"}},
		{"uv run with equals", "uv run --with=tomli x.py", []string{"uv run --with"}},
		{"two runners", "mise exec -- bunx tool", []string{"mise exec", "bunx"}},
		{"path", "./node_modules/.bin/npx tool", []string{"./node_modules/.bin/npx"}},

		{"locked commands", "mise run lint\nmise install\nnpm run x\nbun run exec\nnpm ci\nuv sync --frozen", nil},
		{"uv run", "uv run --frozen ruff check\nuv run --with-requirements requirements.txt x.py", nil},
		{"option of the program", "uv run pytest --with tomli", nil},
		{"go run belongs to script-pins", "go run example.com/tool@v1.4.2", nil},
		{"part of a name", "fake-npx tool\nnpx-cli tool\nmise executor tool", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings, err := ScanRunners("a.sh", []byte(tt.src))
			require.NoError(t, err)
			assert.Equal(t, tt.want, texts(findings))
		})
	}
}

func TestScanRunnersFindsCommandsBehindOthers(t *testing.T) {
	for _, src := range []string{
		"env FOO=1 npx tool",
		`FOO="$(mise which python)" npx tool`,
		"sudo -E npx tool",
		"time npx tool",
		"kit-retry 3 5 npx tool",
		"check metadata npx tool",
		"cd web && npx tool",
		"printf '%s' \"$x\" | npx tool",
		"(cd web && npx tool)",
		"if ! npx tool; then",
		`out="$(npx tool)"`,
		"out=`npx tool`",
		`echo "version: $(npx tool)"`,
		`echo "it's done" && npx tool`,
		`bash -c "cd web && npx tool"`,
		"command -v npx >/dev/null && npx tool",
		"*linux*) npx tool ;;",
		`TOOL="npx tool"`,
		`TOOL="kit-retry 3 5 npx tool"`,
		"TOOL=(npx tool)",
		`make e2e TOOL="npx tool"`,
		`RUNNER="${RUNNER:-npx}"`,
	} {
		findings, err := ScanRunners("a.sh", []byte(src))
		require.NoError(t, err)
		assert.Equal(t, []string{"npx"}, texts(findings), src)
	}
}

func TestScanRunnersSkipsText(t *testing.T) {
	for _, src := range []string{
		"# npx tool",
		"tool # or npx tool",
		"echo run npx tool",
		`echo "install it, then run 'npx tool'"`,
		`say "npx tool builds the site; npx tool checks it"`,
		`SKIPPED+=("$NAME before npx tool")`,
		`MESSAGE="Install it, or run npx tool"`,
		"command -v npx || exit 1",
		"command -v npx uvx",
		"for runner in npx uvx; do",
		"[[ $runner == npx ]] && exit",
		"grep -r npx .",
		"ln -sf /usr/local/bin/bun /usr/local/bin/bunx && true",
		"cp /uv /uvx /usr/local/bin/",
	} {
		findings, err := ScanRunners("a.sh", []byte(src))
		require.NoError(t, err)
		assert.Empty(t, findings, src)
	}
}

func TestScanRunnersFileKinds(t *testing.T) {
	for _, tt := range []struct {
		name, file, src string
		want            []Finding
	}{
		{
			"makefile", "Makefile",
			"NPX ?= npx\nZENSICAL := uvx --from zensical zensical\nHELP := run npx tool\nFLAGS := $(shell mise exec -- go env GOFLAGS)\nlint:\n\t@npx tool\n\t-npx tool\n",
			[]Finding{{1, 8, "npx"}, {2, 13, "uvx"}, {4, 18, "mise exec"}, {6, 3, "npx"}, {7, 3, "npx"}},
		},
		{
			"powershell", "build.ps1",
			"& bunx playwright test\r\n$out = npx tool\r\nnpx.cmd `\r\n  tool\r\nWrite-Host npx tool\r\n",
			[]Finding{{1, 3, "bunx"}, {2, 8, "npx"}, {3, 1, "npx.cmd"}},
		},
		{
			"workflow", ".github/workflows/ci.yml",
			"jobs:\n  a:\n    steps:\n      - name: Run npx tool\n        run: npx tool\n      - run: |\n          echo npx tool\n          mise exec -- tool\n      - run: \"npx tool\"\n",
			[]Finding{{5, 14, "npx"}, {8, 11, "mise exec"}, {9, 15, "npx"}},
		},
		{
			"dockerfile", "Dockerfile",
			"COPY --from=uv /uv /uvx /bin/\nRUN npm ci && \\\n    npx tool\nRUN [\"npx\", \"tool\"]\n",
			[]Finding{{3, 5, "npx"}, {4, 7, "npx"}},
		},
		{
			"package.json", "package.json",
			"{\n  \"description\": \"npx tool\",\n  \"scripts\": {\n    \"lint\": \"FOO=1 npx tool\",\n    \"test\": \"sh -c \\\"npx tool\\\"\",\n    \"npx\": \"tool .\"\n  }\n}\n",
			[]Finding{{4, 20, "npx"}, {5, 22, "npx"}},
		},
		{
			"prek", "prek.toml",
			"[[repos.hooks]]\nname = \"npx tool\"\nentry = \"${RETRY:-} npx tool\"\n",
			[]Finding{{3, 21, "npx"}},
		},
		{
			"pre-commit", ".pre-commit-config.yaml",
			"repos:\n  - hooks:\n      - name: npx tool\n        entry: mise exec -- tool\n",
			[]Finding{{4, 16, "mise exec"}},
		},
		{
			"mise", "mise.toml",
			`[tools]
npx = "latest"
[tasks]
short = "npx tool"
[tasks.lint]
description = "npx tool"
run = "npx tool"
run_windows = 'npx tool'
[tasks.list]
run = [
  "tool",
  "npx tool"]
description = "npx tool"
[tasks.script]
run = """
#!/usr/bin/env bash
npx tool
"""
depends = ["npx tool"]
`,
			[]Finding{{4, 10, "npx"}, {7, 8, "npx"}, {8, 16, "npx"}, {12, 4, "npx"}, {17, 1, "npx"}},
		},
		{"mise in a config directory", ".config/mise/config.toml", "[tasks.a]\nrun = \"npx tool\"\n", []Finding{{2, 8, "npx"}}},
		{"other files", "README.md", "npx tool\n", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			findings, err := ScanRunners(tt.file, []byte(tt.src))
			require.NoError(t, err)
			assert.Equal(t, tt.want, findings)
		})
	}
}

func TestIgnoreRunner(t *testing.T) {
	findings, err := ScanRunners("a.sh", []byte(`npx a # kennlint:ignore tool-runners: checks npx itself
# kennlint:ignore tool-runners: checks npx itself
npx b
npx c # kennlint:ignore tool-runners:
npx d # kennlint:ignore script-pins: other check
`))
	require.NoError(t, err)
	assert.Equal(t, []Finding{{4, 1, "npx"}, {5, 1, "npx"}}, findings)
}

func TestScanLeavesMiseTasksToRunners(t *testing.T) {
	findings, err := Scan("mise.toml", []byte("[tasks.a]\nrun = \"go run example.com/tool@v1.4.2\"\n"))
	require.NoError(t, err)
	assert.Empty(t, findings)
}
