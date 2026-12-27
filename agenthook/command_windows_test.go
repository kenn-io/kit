package agenthook

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Each agent starts the written command as its own code does, from folders whose
// names mean something to PowerShell or cmd.exe.
func TestWindowsHookCommandsStart(t *testing.T) {
	program, err := os.ReadFile(os.Getenv("ComSpec"))
	require.NoError(t, err)
	powerShell := func(command string, _ []string) *exec.Cmd {
		return exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", command)
	}
	cmd := func(command string, _ []string) *exec.Cmd {
		started := exec.CommandContext(t.Context(), os.Getenv("ComSpec"))
		started.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "` + command + `"`}
		return started
	}
	direct := func(command string, args []string) *exec.Cmd {
		return exec.CommandContext(t.Context(), command, args...)
	}
	for _, folder := range []string{"Ann Smith", "O'Brien", "R&D", "a=b", "a;b,c"} {
		executable := filepath.Join(t.TempDir(), folder, "hook.exe")
		require.NoError(t, os.MkdirAll(filepath.Dir(executable), 0o700))
		require.NoError(t, os.WriteFile(executable, program, 0o700))
		for agent, start := range map[Agent]func(string, []string) *exec.Cmd{
			AgentGemini: powerShell, AgentCursor: powerShell, AgentDroid: cmd, AgentQwen: direct,
		} {
			t.Run(string(agent)+" "+folder, func(t *testing.T) {
				opts := InstallOptions{
					ConfigPath: filepath.Join(t.TempDir(), "hooks.json"), Executable: executable,
					Arguments: []string{"/d", "/c", "echo", "example-hook"}, Marker: "echo example-hook",
					Hooks: []Hook{{Event: EventStop}},
				}
				_, err := Install(agent, opts)
				require.NoError(t, err)
				result, err := PlanInstall(agent, opts)
				require.NoError(t, err)
				assert.False(t, result.Changed)
				handler := firstHandler(t, result.Data)

				output, err := start(handler.Command, handler.Args).CombinedOutput()

				require.NoError(t, err, string(output))
				assert.Contains(t, string(output), "example-hook")
			})
		}
	}
}

type writtenHandler struct {
	Command string           `json:"command"`
	Args    []string         `json:"args"`
	Hooks   []writtenHandler `json:"hooks"`
}

func firstHandler(t *testing.T, data []byte) writtenHandler {
	t.Helper()
	var root map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(data, &root))
	if hooks, ok := root["hooks"]; ok { // Droid keeps its events at the top level.
		require.NoError(t, json.Unmarshal(hooks, &root))
		delete(root, "hooks")
		delete(root, "version")
	}
	for _, raw := range root {
		var entries []writtenHandler
		require.NoError(t, json.Unmarshal(raw, &entries))
		require.NotEmpty(t, entries)
		if len(entries[0].Hooks) > 0 {
			return entries[0].Hooks[0]
		}
		return entries[0]
	}
	require.Fail(t, "no hook written")
	return writtenHandler{}
}
