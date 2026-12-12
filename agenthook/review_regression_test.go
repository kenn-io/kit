package agenthook

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestForeignPOSIXDiagnosticOmitsUnrelatedWindowsCommand(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/other `+testMarker+`","commandWindows":"unrelated.exe"}`)
	opts := claudeOptions(path)
	result, err := Install(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	foreign := ForeignHook{Event: "SessionStart", Command: "/other " + testMarker}
	assert.Equal(t, []ForeignHook{foreign}, result.Foreign)
	assert.Equal(t, `SessionStart "/other `+testMarker+`"`, result.Foreign[0].String())
}

func TestCursorAdoptionPreservesForeignCompoundQuotedMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	before := []byte(`{"version":1,"hooks":{"sessionStart":[{"command":"/old/tool marker"},{"command":"other mar\"ker\"; another"}]}}`)
	require.NoError(t, os.WriteFile(path, before, 0o600))
	opts := InstallOptions{ConfigPath: path, Command: "/new/tool marker", Marker: "marker", Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true}
	result, err := Install(AgentCursor, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	assert.False(t, result.Changed)
	after, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, before, after)
}

func TestAdoptionRequiresSameExecutable(t *testing.T) {
	for _, tc := range []struct {
		name, old, new string
		adopted        bool
	}{
		{"other executable", "/other/different marker", "/new/tool marker", false},
		{"moved directory", "/old/tool marker", "/new/tool marker", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeForeignClaudeConfig(t, `{"type":"command","command":`+strconv.Quote(tc.old)+`}`)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			opts := InstallOptions{ConfigPath: path, Command: tc.new, Marker: "marker", Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true}
			_, err = Install(AgentClaude, opts)
			if tc.adopted {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrForeignHook)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestAdoptionExecutableCase(t *testing.T) {
	for _, tc := range []struct {
		name, oldPOSIX, oldWindows, newPOSIX, newWindows string
		match                                            bool
	}{
		{"directory and extension", "/old/tool", `& 'C:\old\Tool.EXE'`, "/new/tool", `& 'D:\new\tool'`, true},
		{"extensionless case", "/old/tool", `& 'C:\old\TOOL'`, "/new/tool", `& 'D:\new\tool.exe'`, true},
		{"extension only", "/old/tool", `& 'C:\old\Tool.EXE'`, "/new/tool", `& 'D:\new\Tool'`, true},
		{"other windows executable", "/old/tool", `& 'C:\old\other.exe'`, "/new/tool", `& 'D:\new\tool.exe'`, false},
		{"posix case", "/old/Tool", `& 'C:\old\tool'`, "/new/tool", `& 'D:\new\tool'`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := map[string]any{"command": tc.oldPOSIX + " marker", "commandWindows": tc.oldWindows + " marker"}
			desired := map[string]any{"command": tc.newPOSIX + " marker", "commandWindows": tc.newWindows + " marker"}
			owner := &ownership{marker: "marker", matchArgs: true}
			owner.adopt("event", "", nestedText(desired))
			assert.Equal(t, tc.match, owner.previouslyOwned("event", "", nestedText(old), old, nil))
		})
	}
}

func TestAdoptionKeepsExpansionBoundaries(t *testing.T) {
	for _, command := range []string{
		`other --source "$HOME" shared-agent-hook-test`,
		`other --source; shared-agent-hook-test`,
	} {
		for _, replace := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s replace=%t", command, replace), func(t *testing.T) {
				path := writeForeignClaudeConfig(t, `{"type":"command","command":`+strconv.Quote(command)+`}`)
				opts := InstallOptions{ConfigPath: path, Command: "/new/tool " + testMarker, Marker: testMarker, Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true, ReplaceForeign: replace}
				_, err := Install(AgentClaude, opts)
				require.NoError(t, err)
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Contains(t, string(data), "other --source")
				assert.Contains(t, string(data), "/new/tool")
			})
		}
	}
}

func TestWindowsHookWords(t *testing.T) {
	for _, tc := range []struct {
		command string
		words   []string
	}{
		{`C:\old\tool.exe marker`, []string{`C:\old\tool.exe`, "marker"}},
		{`"C:\Program Files\tool.exe" --a "b c"`, []string{`C:\Program Files\tool.exe`, "--a", "b c"}},
		{`tool.exe a\"b c\\`, []string{"tool.exe", `a"b`, `c\\`}},
	} {
		words, err := windowsHookWords(tc.command)
		require.NoError(t, err, tc.command)
		assert.Equal(t, tc.words, words, tc.command)
	}
	_, err := windowsHookWords(`tool.exe a & b`)
	require.Error(t, err)
}

func TestCursorAdoptionMovesWindowsPaths(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Cursor runs command through the Windows command line")
	}
	path := filepath.Join(t.TempDir(), "hooks.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"hooks":{"sessionStart":[{"command":"C:\\old\\tool.exe marker"}]}}`), 0o600))
	opts := InstallOptions{ConfigPath: path, Command: `C:\new\tool.exe marker`, Marker: "marker", Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true}
	_, err := Install(AgentCursor, opts)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "old")
}

func setWindowsHost(t *testing.T) {
	t.Helper()
	previous := windowsHost
	windowsHost = true
	t.Cleanup(func() { windowsHost = previous })
}

func TestWindowsHostExecutableFolding(t *testing.T) {
	setWindowsHost(t)
	old := map[string]any{"command": `C:\old\Tool.EXE`, "args": []any{"marker"}}
	desired := map[string]any{"command": `D:\new\tool`, "args": []any{"marker"}}
	owner := &ownership{marker: "marker", matchArgs: true}
	owner.adopt("event", "", nestedText(desired))
	assert.True(t, owner.previouslyOwned("event", "", nestedText(old), old, nil))
}

func TestDirectFieldLiteralsStaySeparate(t *testing.T) {
	text := directText(map[string]any{"command": "x a", "bash": "b y"})
	assert.False(t, text.parsedContains("a b"))
}

func TestAgyOmitsPOSIXLiteralOnWindows(t *testing.T) {
	setWindowsHost(t)
	text := agyText(map[string]any{"command": `other 'marker' x`})
	text.variants = nil
	assert.False(t, text.parsedContains("marker x"))
}

func TestExecutableNameBackslash(t *testing.T) {
	assert.Equal(t, `a\b`, executableName(`/old/a\b`, false))
	assert.Equal(t, "b", executableName(`C:\old\a\B`, true))
}

func TestPowerShellCompoundMarkerIsForeign(t *testing.T) {
	windows := `& 'C:\old\tool.exe' run; & 'C:\old\tool.exe' --source 'shared-agent-hook-test'`
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/opt/other","commandWindows":`+strconv.Quote(windows)+`}`)
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	opts := claudeOptions(path)
	opts.AdoptMatchingArguments = true
	_, err = Install(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestPowerShellLiteralKeepsExpansionBoundaries(t *testing.T) {
	text, err := powerShellLiteralText(`& 'x' --source $env:A shared-agent-hook-test; --source 'a''b' "c d"`)
	require.NoError(t, err)
	assert.NotContains(t, text, testMarker)
	assert.Contains(t, text, "--source a'b c d")
}

func TestPowerShellCompoundMarkerSpellings(t *testing.T) {
	for _, tc := range []struct{ name, windows string }{
		{"extra spaces", `& 'C:\old\tool.exe' run;  & 'C:\old\tool.exe'  --source   'shared-agent-hook-test'`},
		{"comment with apostrophe", `& 'C:\old\tool.exe' run; & 'C:\old\tool.exe' --source 'shared-agent-hook-test' # don't duplicate`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeForeignClaudeConfig(t, `{"type":"command","command":"/opt/other","commandWindows":`+strconv.Quote(tc.windows)+`}`)
			opts := claudeOptions(path)
			opts.AdoptMatchingArguments = true
			_, err := Install(AgentClaude, opts)
			require.ErrorIs(t, err, ErrForeignHook)
		})
	}
}

func TestPowerShellLiteralTextRules(t *testing.T) {
	text, err := powerShellLiteralText(`other "shared-agent-hook-""test"`)
	require.NoError(t, err)
	assert.NotContains(t, text, "shared-agent-hook-test")
	assert.Contains(t, text, `shared-agent-hook-"test`)

	text, err = powerShellLiteralText("a#b # skip 'this\nc")
	require.NoError(t, err)
	assert.Equal(t, "a#b \x00c", strings.ReplaceAll(text, "\n", "\x00"))
	_, err = powerShellLiteralText(`'open # not a comment`)
	require.Error(t, err)
}

func TestExpansionSourceTextIsNotMarker(t *testing.T) {
	owner := &ownership{marker: "MYAPP_HOOK run", matchArgs: true}
	assert.False(t, owner.marked("event", "", shellText(`other $MYAPP_HOOK 'run'`)))
}

func TestWindowsHostShellTextParsesNatively(t *testing.T) {
	setWindowsHost(t)
	owner := &ownership{marker: "marker", matchArgs: true}
	owner.adopt("event", "", shellText(`D:\new\tool marker`))
	assert.True(t, owner.previouslyOwned("event", "", shellText(`C:\old\Tool.EXE marker`), nil, nil))
}

func TestPowerShellLiteralTextEmptyArguments(t *testing.T) {
	for _, tc := range []struct{ command, want string }{
		{`--source '' shared-agent-hook-test`, "--source  shared-agent-hook-test"},
		{`--source "" shared-agent-hook-test`, "--source  shared-agent-hook-test"},
		{`a''b  c`, "ab c"},
		{`'x '  y  `, "x  y "},
	} {
		text, err := powerShellLiteralText(tc.command)
		require.NoError(t, err, tc.command)
		assert.Equal(t, tc.want, text, tc.command)
	}
	text, err := powerShellLiteralText(`--source '' shared-agent-hook-test`)
	require.NoError(t, err)
	assert.NotContains(t, text, testMarker)
}

func TestPowerShellBacktickEscapesQuotes(t *testing.T) {
	for _, tc := range []struct{ name, windows string }{
		{"inside double quotes", "other \"a`\" b\"; & 'tool.exe' --source 'shared-agent-hook-test'"},
		{"outside quotes", "other `'; & 'tool.exe' --source 'shared-agent-hook-test'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeForeignClaudeConfig(t, `{"type":"command","command":"/opt/other","commandWindows":`+strconv.Quote(tc.windows)+`}`)
			opts := claudeOptions(path)
			opts.AdoptMatchingArguments = true
			_, err := Install(AgentClaude, opts)
			require.ErrorIs(t, err, ErrForeignHook)
		})
	}
}

func TestPowerShellBlockComment(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/opt/other","commandWindows":`+strconv.Quote(`other <# don't #> & 'tool.exe' --source 'shared-agent-hook-test'`)+`}`)
	opts := claudeOptions(path)
	opts.AdoptMatchingArguments = true
	_, err := Install(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)

	text, err := powerShellLiteralText("a <# --source shared-agent-hook-test #>b")
	require.NoError(t, err)
	assert.Equal(t, "a \x00b", text)
	_, err = powerShellLiteralText("a <# open")
	require.Error(t, err)
}
