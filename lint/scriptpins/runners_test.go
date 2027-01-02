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
		{"mise exec after quoted values", "mise -C 'web app' exec -- tool\nmise -C web\\ app exec -- tool\nuv run --python '3.14 x' --with tomli x.py", []string{"mise -C 'web app' exec", `mise -C web\ app exec`, "uv run --python '3.14 x' --with"}},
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
		{"windows extensions", "mise.exe exec -- tool\nnpm.cmd exec tool\nuv.exe run --with tomli x.py", []string{"mise.exe exec", "npm.cmd exec", "uv.exe run --with"}},
		{"path after a separator", "echo done;./node_modules/.bin/npx tool", []string{"./node_modules/.bin/npx"}},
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
		"if ! npx tool; then exit; fi",
		`out="$(npx tool)"`,
		"out=`npx tool`",
		`echo "version: $(npx tool)"`,
		`echo "it's done" && npx tool`,
		`bash -c "cd web && npx tool"`,
		"command -v npx >/dev/null && npx tool",
		"case $os in *linux*) npx tool ;; esac",
		"bash <<'EOF'\ncat <<<x\nnpx tool\nEOF",
		"bash -c 'echo \"it'\\''s\"; npx tool'",
		"npx\\\n tool",
		"if (Test-Path x) { npx tool } # not a shell command",
		"command -v npx;npx tool",
		`TOOL="npx tool"`,
		`TOOL="kit-retry 3 5 npx tool"`,
		"TOOL=(npx tool)",
		`make e2e TOOL="npx tool"`,
		`RUNNER="${RUNNER:-npx}"`,
		"RUNNER=${RUNNER:-npx}",
		"${RUNNER:-npx} tool",
		`bash -c 'cd "$(npx tool)"'`,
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
		`echo TOOL="npx tool"`,
		`echo bash -c "npx tool"`,
		"sudo -E echo npx tool",
		"sudo -u root echo npx tool",
		"MESSAGE='Use $(npx tool) for formatting'",
		"MESSAGE='`npx tool` formats'",
		"bash -c 'true # npx tool'",
		"check npx || exit 1",
		"command -v npx uvx",
		"for runner in npx uvx; do :; done",
		"[[ $runner == npx ]] && exit",
		"case $runner in npx | uvx) exit ;; esac",
		"cat >README <<EOF\nRun this:\nnpx tool\nEOF",
		"cp a b # it's for npx tool",
		"x=${y#npx tool}",
		"grep -r npx .",
		"ln -sf /usr/local/bin/bunx /usr/local/bin/tool",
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
			"NPX ?= npx\nZENSICAL := uvx --from zensical zensical\nHELP := run npx tool\nFLAGS := $(shell mise exec -- go env GOFLAGS)\nlint:\n\t@npx tool\n\t-npx tool\n$(error run npx tool; npx tool)\nOUT = '$(shell npx tool)'\nifeq ($(shell command -v npx 2>/dev/null),)\n\t@echo '$(shell npx tool)' '$$(npx tool)'\n\tout=$$(npx tool); $(RETRY) npx tool $@ $< # npx tool\nRUN = $(RETRY) npx tool\nOUT != npx tool\n\t$(call retry,npx tool)\n",
			[]Finding{{1, 8, "npx"}, {2, 13, "uvx"}, {4, 18, "mise exec"}, {6, 3, "npx"}, {7, 3, "npx"}, {9, 16, "npx"}, {11, 17, "npx"}, {12, 9, "npx"}, {12, 29, "npx"}, {13, 16, "npx"}, {14, 8, "npx"}, {15, 15, "npx"}},
		},
		{
			"powershell", "build.ps1",
			"& bunx playwright test\r\n$out = npx tool\r\nnpx.cmd `\r\n  tool\r\nWrite-Host npx tool\r\n.\\bin\\npx.cmd tool\r\n& \"C:\\Program Files\\npx.cmd\" tool\r\n$tool = \"npx tool\"\r\n",
			[]Finding{{1, 3, "bunx"}, {2, 8, "npx"}, {3, 1, "npx.cmd"}, {6, 1, `.\bin\npx.cmd`}, {7, 4, `C:\Program Files\npx.cmd`}, {8, 10, "npx"}},
		},
		{
			"workflow", ".github/workflows/ci.yml",
			"jobs:\n  a:\n    steps:\n      - name: Run npx tool\n        run: npx tool\n      - run: |\n          echo npx tool\n          mise exec -- tool\n      - run: \"npx tool\"\n",
			[]Finding{{5, 14, "npx"}, {8, 11, "mise exec"}, {9, 15, "npx"}},
		},
		{
			"workflow strings", ".github/workflows/ci.yml",
			`env:
  TOOL: npx tool
  MESSAGE: "Run npx tool"
jobs:
  a:
    steps:
      - run: "check \"it's\" npx tool"
      - run: 'check ''a'' npx tool'
      - run: "check a \
          npx tool"
      - run: >-
          check a
          npx tool
      - run: check a
          npx tool # npx other
`,
			[]Finding{{2, 9, "npx"}, {7, 30, "npx"}, {8, 27, "npx"}, {10, 11, "npx"}, {13, 11, "npx"}, {15, 11, "npx"}},
		},
		{
			"dockerfile", "Dockerfile",
			"COPY --from=uv /uv /uvx /bin/\nRUN npm ci && \\\n    npx tool\nRUN [\"npx\", \"tool\"]\nRUN --network=none npx tool\nRUN command -v npx node\nONBUILD RUN --network=none cp /uv /uvx /bin/\nRUN [\"echo\", \"npx\", \"tool\"]\nRUN [\"echo\", \"a; npx tool\"]\nRUN [\"sh\", \\\n  \"-c\", \"npx tool\"]\nRUN [ -e npx -o -d web ] && npx tool\nRUN [\"sh\", \"-c\", \"echo ready\\nnpx tool\"]\nRUN [\"grep\", \"-c\", \"npx tool\"]\nRUN <<EOF\nnpx tool\nEOF\nRUN a && \\\n  # npx tool\n  npx tool\n",
			[]Finding{{3, 5, "npx"}, {4, 7, "npx"}, {5, 20, "npx"}, {11, 10, "npx"}, {12, 29, "npx"}, {13, 31, "npx"}, {16, 1, "npx"}, {20, 3, "npx"}},
		},
		{
			"package.json", "package.json",
			"{\n  \"description\": \"npx tool\",\n  \"scripts\": {\n    \"lint\": \"FOO=1 npx tool\",\n    \"test\": \"sh -c \\\"npx tool\\\"\",\n    \"npx\": \"tool .\"\n  }\n}\n",
			[]Finding{{4, 20, "npx"}, {5, 22, "npx"}},
		},
		{
			"package.json on one line", "package.json",
			`{"description":"npx tool","scripts":{"a":"echo \"ready; npx tool\"","b":"\u0061 \"x\" && npx tool","c":["npx tool"]},"files":["npx tool"]}`,
			[]Finding{{1, 90, "npx"}},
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
npx = "11.0.0"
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
		{
			"mise values", "mise.toml",
			`[tasks]
inline = { description = "npx tool", run = "npx tool" }
[tasks.list]
run = ["[ -d node_modules ] || npm ci", # npx tool
  { task = "npx tool" }, """npx tool""", "true # npx tool"]
[tasks.env.env]
run = "npx tool"
[tasks.joined]
run = """
check \
  "a" npx tool
"""
[hooks]
enter = "npx tool"
preinstall = [{ script = "npx tool" }]
[[watch_files]]
run = "npx tool"
[deps.web]
run = "npx tool"
[task_templates.a]
run = "npx tool"
[env]
run = "npx tool"
`,
			[]Finding{{2, 45, "npx"}, {5, 29, "npx"}, {11, 7, "npx"}, {14, 10, "npx"}, {15, 27, "npx"}, {17, 8, "npx"}, {19, 8, "npx"}, {21, 8, "npx"}},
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

func TestScanRunnersRejectsMalformedConfiguration(t *testing.T) {
	for _, tt := range []struct{ file, src, want string }{
		{"mise.toml", "[tasks.a]\nrun = \n", "line 2, column 7: invalid TOML: "},
		{"prek.toml", "[[repos.hooks]\n", "line 1, column "},
		{"package.json", `{"scripts": {"a": "npx tool"`, "invalid JSON: "},
		{"package.json", `{"scripts": []}`, "scripts is not a JSON object"},
	} {
		for _, scan := range []func(string, []byte) ([]Finding, error){Scan, ScanRunners} {
			_, err := scan(tt.file, []byte(tt.src))
			assert.ErrorContains(t, err, tt.want, tt.file)
		}
	}
}

func TestScanRunnersReadsPackagesWithoutScripts(t *testing.T) {
	for _, src := range []string{"", "\n", `{"scripts": null}`, "\ufeff{}"} {
		findings, err := ScanRunners("package.json", []byte(src))
		require.NoError(t, err, "%q", src)
		assert.Empty(t, findings, "%q", src)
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
