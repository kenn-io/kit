package agentcli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setTestGOOS(t *testing.T, goos string) {
	t.Helper()
	prev := currentGOOS
	currentGOOS = goos
	t.Cleanup(func() { currentGOOS = prev })
}

func setTestLookPath(t *testing.T, fn func(string) (string, error)) {
	t.Helper()
	prev := lookPath
	lookPath = fn
	t.Cleanup(func() { lookPath = prev })
}

func setTestMaxArgPromptBytes(t *testing.T, limit int) {
	t.Helper()
	prev := maxArgPromptBytesOverride
	maxArgPromptBytesOverride = limit
	t.Cleanup(func() { maxArgPromptBytesOverride = prev })
}

func TestWindowsBatchShimRefusedForArgumentPrompts(t *testing.T) {
	setTestGOOS(t, "windows")
	setTestLookPath(t, func(file string) (string, error) {
		if file == "muse" || file == "kiro-cli" {
			return `C:\npm\` + file + ".cmd", nil
		}
		return "", errors.New("not found")
	})

	injected := Prompt{Text: `say "hi & echo TEST>test.txt`}
	for _, tc := range []struct {
		label   string
		name    Name
		command Command
		request Request
		wantErr bool
	}{
		{"explicit .cmd on muse", Muse, Command{Executable: `C:\npm\muse.cmd`}, Request{Mode: NonInteractive, Prompt: injected}, true},
		{"trailing dot .cmd. on muse", Muse, Command{Executable: `C:\npm\muse.cmd.`}, Request{Mode: NonInteractive, Prompt: injected}, true},
		{"explicit .BAT on kiro", Kiro, Command{Executable: `C:\npm\kiro.BAT`}, Request{Mode: NonInteractive, Prompt: injected}, true},
		{"PATH-resolved .cmd on muse", Muse, Command{}, Request{Mode: NonInteractive, Prompt: injected}, true},
		{"PATH-resolved .cmd on kiro", Kiro, Command{}, Request{Mode: NonInteractive, Prompt: injected}, true},
		{"relative extensionless path on muse refused", Muse, Command{Executable: `bin\muse`}, Request{Mode: NonInteractive, Prompt: injected}, true},
		{"relative .exe path on muse allowed", Muse, Command{Executable: `bin\muse.exe`}, Request{Mode: NonInteractive, Prompt: injected}, false},
		{"interactive pi .cmd with prompt", Pi, Command{Executable: `C:\npm\pi.cmd`}, Request{Mode: Interactive, Prompt: injected}, true},
		{"noninteractive pi .cmd with file arg", Pi, Command{Executable: `C:\npm\pi.cmd`}, Request{Mode: NonInteractive, Prompt: Prompt{Files: []string{"a & b.md"}}}, true},
		{"interactive codex .cmd with prompt", Codex, Command{Executable: `C:\npm\codex.cmd`}, Request{Mode: Interactive, Prompt: injected}, true},
		{"interactive claude .cmd with prompt", Claude, Command{Executable: `C:\npm\claude.cmd`}, Request{Mode: Interactive, Prompt: injected}, true},
		{"native .exe on muse allowed", Muse, Command{Executable: `C:\bin\muse.exe`}, Request{Mode: NonInteractive, Prompt: injected}, false},
		{"noninteractive copilot .cmd uses stdin", Copilot, Command{Executable: `C:\npm\copilot.cmd`}, Request{Mode: NonInteractive, Prompt: injected}, false},
		{"noninteractive pi .cmd uses stdin", Pi, Command{Executable: `C:\npm\pi.cmd`}, Request{Mode: NonInteractive, Prompt: injected}, false},
		{"empty prompt on .cmd allowed", Muse, Command{Executable: `C:\npm\muse.cmd`}, Request{Mode: NonInteractive}, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			agent, err := New(tc.name, tc.command)
			require.NoError(t, err)
			inv, err := agent.Start(tc.request)
			if tc.wantErr {
				require.ErrorContains(t, err, "batch file")
				return
			}
			require.NoError(t, err)
			assert.NotEmpty(t, inv.Argv)
		})
	}
}

func TestArgumentPromptSizeLimit(t *testing.T) {
	setTestMaxArgPromptBytes(t, 32)
	setTestGOOS(t, "linux")

	over := Prompt{Text: strings.Repeat("a", 33)}
	exact := Prompt{Text: strings.Repeat("a", 32)}

	for _, tc := range []struct {
		name Name
		mode Mode
	}{
		{Kiro, NonInteractive},
		{Muse, NonInteractive},
		{Muse, Interactive},
		{Codex, Interactive},
		{Claude, Interactive},
		{Pi, Interactive},
	} {
		t.Run(string(tc.name)+"/"+string(tc.mode), func(t *testing.T) {
			agent, err := New(tc.name, Command{})
			require.NoError(t, err)
			_, err = agent.Start(Request{Mode: tc.mode, Prompt: over})
			require.ErrorIs(t, err, ErrPromptTooLarge)

			inv, err := agent.Start(Request{Mode: tc.mode, Prompt: exact})
			require.NoError(t, err)
			assert.NotEmpty(t, inv.Argv)
		})
	}

	// Noninteractive Copilot and Pi send prompt text on stdin, bypassing the arg cap.
	for _, name := range []Name{Copilot, Pi} {
		t.Run(string(name)+"/stdin", func(t *testing.T) {
			agent, err := New(name, Command{})
			require.NoError(t, err)
			inv, err := agent.Start(Request{Mode: NonInteractive, Prompt: over})
			require.NoError(t, err)
			require.NotNil(t, inv.Stdin)
			assert.Equal(t, over.Text, *inv.Stdin)
		})
	}

	// Windows counts the full escaped CreateProcessW UTF-16 command line,
	// matching Go's syscall.EscapeArg rules (quotes without spaces are NOT
	// wrapped in extra surrounding quotes).
	t.Run("windows counts escaped full command line", func(t *testing.T) {
		setTestGOOS(t, "windows")
		setTestLookPath(t, func(string) (string, error) { return "", errors.New("not found") })

		// Verify exact syscall.EscapeArg parity: no outer quotes when no space/tab.
		assert.Equal(t, `a\"b`, escapeWindowsArg(`a"b`))
		assert.Equal(t, `"a \"b"`, escapeWindowsArg(`a "b`))

		// Exact boundary: `muse.exe exec -- a\"b` = 8+1+4+1+2+1+4 + 1(NUL) = 22 UTF-16 units.
		setTestMaxArgPromptBytes(t, 22)
		agent, err := NewMuse(Command{Executable: "muse.exe"})
		require.NoError(t, err)
		inv, err := agent.Start(Request{Mode: NonInteractive, Prompt: Prompt{Text: `a"b`}})
		require.NoError(t, err)
		assert.Equal(t, []string{"muse.exe", "exec", "--", `a"b`}, inv.Argv)

		// One unit over (23 > 22) must fail with ErrPromptTooLarge.
		_, err = agent.Start(Request{Mode: NonInteractive, Prompt: Prompt{Text: `a"bc`}})
		require.ErrorIs(t, err, ErrPromptTooLarge)
	})
}

func TestCodexWindowsDisableUserConfigSandbox(t *testing.T) {
	setTestGOOS(t, "windows")
	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)

	codex, err := NewCodex(Command{})
	require.NoError(t, err)

	// Without user config, defaults windows.sandbox="elevated" before caller overrides.
	got, err := codex.Start(Request{
		Mode:              NonInteractive,
		DisableUserConfig: true,
		Sandbox:           SandboxReadOnly,
		ConfigOverrides:   []string{"feature.x=true"},
	})
	require.NoError(t, err)
	assert.Contains(t, got.Argv, `windows.sandbox="elevated"`)
	assert.Less(t, indexOf(got.Argv, `windows.sandbox="elevated"`), indexOf(got.Argv, "feature.x=true"))

	// Preserves user's configured windows.sandbox="unelevated" and "mxc" when set in config.toml.
	for _, backend := range []string{"unelevated", "mxc"} {
		require.NoError(t, os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("[windows]\nsandbox = \""+backend+"\"\n"), 0o600))
		fromUser, err := codex.Start(Request{
			Mode:              NonInteractive,
			DisableUserConfig: true,
			Sandbox:           SandboxReadOnly,
		})
		require.NoError(t, err)
		assert.Contains(t, fromUser.Argv, `windows.sandbox="`+backend+`"`)
		assert.NotContains(t, fromUser.Argv, `windows.sandbox="elevated"`)
	}

	// Noninteractive default sandbox also forwards windows.sandbox because codex exec defaults to read-only.
	defaultSandbox, err := codex.Start(Request{
		Mode:              NonInteractive,
		DisableUserConfig: true,
	})
	require.NoError(t, err)
	assert.Contains(t, defaultSandbox.Argv, `windows.sandbox="mxc"`)

	// Caller ConfigOverrides wins without duplicate windows.sandbox flag.
	overridden, err := codex.Start(Request{
		Mode:              NonInteractive,
		DisableUserConfig: true,
		Sandbox:           SandboxReadOnly,
		ConfigOverrides:   []string{`windows.sandbox="elevated"`},
	})
	require.NoError(t, err)
	assert.NotContains(t, overridden.Argv, `windows.sandbox="mxc"`)
	assert.Contains(t, overridden.Argv, `windows.sandbox="elevated"`)

	// ApprovalBypass or SandboxDangerFullAccess does not emit windows.sandbox.
	for _, req := range []Request{
		{Mode: NonInteractive, DisableUserConfig: true, Approval: ApprovalBypass},
		{Mode: NonInteractive, DisableUserConfig: true, Sandbox: SandboxDangerFullAccess},
	} {
		inv, err := codex.Start(req)
		require.NoError(t, err)
		assert.NotContains(t, inv.Argv, `windows.sandbox="mxc"`)
		assert.NotContains(t, inv.Argv, `windows.sandbox="elevated"`)
	}
}

func indexOf(slice []string, want string) int {
	for i, s := range slice {
		if s == want {
			return i
		}
	}
	return -1
}
