package agenthook

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdoptionExecutableCase(t *testing.T) {
	for _, tc := range []struct {
		name, oldPOSIX, oldWindows, newPOSIX, newWindows string
		match                                            bool
	}{
		{"windows folds directory, extension, and case", "/old/tool", `& 'C:\old\Tool.EXE'`, "/new/tool", `& 'D:\new\tool'`, true},
		{"other windows executable", "/old/tool", `& 'C:\old\other.exe'`, "/new/tool", `& 'D:\new\tool.exe'`, false},
		{"powershell command alone", `& 'C:\old\Tool.EXE'`, `& 'C:\old\Tool.EXE'`, `& 'D:\new\tool'`, `& 'D:\new\tool'`, true},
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

func TestExecutableName(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		windows    bool
		want       string
	}{
		{"extension stripped and folded", `C:\old\Tool.EXE`, true, "tool"},
		{"extensionless case folded", `C:\old\TOOL`, true, "tool"},
		{"extension only differs", `D:\new\Tool`, true, "tool"},
		{"other extension kept", `C:\old\tool.txt`, true, "tool.txt"},
		{"windows backslash separator", `C:\old\a\B`, true, "b"},
		{"posix backslash is a name character", `/old/a\b`, false, `a\b`},
		{"posix case-sensitive", "/old/Tool.EXE", false, "Tool.EXE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, executableName(tc.path, tc.windows))
		})
	}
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

func TestHermesHookInstallPreservesEmojiAndFlowValues(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "config.yaml")
	original := "hype: \"ship it 🔥 🚀\"\nflags: {draft}\nq: [1:30, off]\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

	opts := InstallOptions{
		ConfigPath: path,
		Command:    "/opt/tool hook-marker",
		Marker:     "hook-marker",
		Hooks:      []Hook{{Event: EventSessionStart}},
	}
	res, err := Install(AgentHermes, opts)
	require.NoError(t, err)
	assert.True(t, res.Changed)

	text := string(res.Data)
	assert.Contains(t, text, "hype: \"ship it 🔥 🚀\"\n")
	assert.NotContains(t, text, `\U0001F525`)
	assert.NotContains(t, text, `\U0001F680`)
	assert.Contains(t, text, "flags: {draft: null}\n")
	assert.Contains(t, text, "q: [1:30, off]\n")

	again, err := Install(AgentHermes, opts)
	require.NoError(t, err)
	assert.False(t, again.Changed)
	assert.Equal(t, text, string(again.Data))
}
