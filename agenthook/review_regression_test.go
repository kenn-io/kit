package agenthook

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func TestWindowsExecFormFoldsExecutableNames(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows commands fold executable names")
	}
	old := map[string]any{"command": `C:\old\Tool.EXE`, "args": []any{"marker"}}
	desired := map[string]any{"command": `D:\new\tool`, "args": []any{"marker"}}
	owner := &ownership{marker: "marker", matchArgs: true}
	owner.adopt("event", "", nestedText(desired))
	assert.True(t, owner.previouslyOwned("event", "", nestedText(old), old, nil))
}

func TestExecutableNameBackslash(t *testing.T) {
	assert.Equal(t, `a\b`, executableName(`/old/a\b`, false))
	assert.Equal(t, "b", executableName(`C:\old\a\B`, true))
}

func TestExpansionSourceTextIsNotMarker(t *testing.T) {
	owner := &ownership{marker: "MYAPP_HOOK run", matchArgs: true}
	assert.False(t, owner.marked("event", "", shellText(`other $MYAPP_HOOK 'run'`)))
}

func TestWindowsShellTextParsesNatively(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Hermes runs command through the Windows command line")
	}
	owner := &ownership{marker: "marker", matchArgs: true}
	owner.adopt("event", "", shellText(`D:\new\tool marker`))
	assert.True(t, owner.previouslyOwned("event", "", shellText(`C:\old\Tool.EXE marker`), nil, nil))
}
