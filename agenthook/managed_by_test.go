package agenthook_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"go.kenn.io/kit/agenthook"
)

func TestManagedBy(t *testing.T) {
	tests := []struct {
		name  string
		agent agenthook.Agent
		hook  map[string]any
		group map[string]any
		want  string
	}{
		{"comment wins", agenthook.AgentClaude, map[string]any{"command": `run # comment:hook`, "_managedBy": "entry:hook"}, map[string]any{"_managedBy": "group:hook"}, "comment"},
		{"quoted hash", agenthook.AgentClaude, map[string]any{"command": `run 'file#tag:hook'`, "_managedBy": "entry:hook"}, nil, "entry"},
		{"group tag", agenthook.AgentClaude, map[string]any{"command": "run"}, map[string]any{"_managedBy": "group:hook"}, "group"},
		{"entry before group", agenthook.AgentClaude, map[string]any{"command": "run", "_managedBy": "entry:hook"}, map[string]any{"_managedBy": "group:hook"}, "entry"},
		{"exec argument is not a comment", agenthook.AgentClaude, map[string]any{"command": "run", "args": []any{"# other:hook"}}, nil, ""},
		{"windows comment with exec", agenthook.AgentClaude, map[string]any{"command": "run", "args": []any{"arg"}, "commandWindows": "& run # windows:hook"}, nil, "windows"},
		{"copilot bash", agenthook.AgentCopilot, map[string]any{"bash": "run # bash:hook", "powershell": "run # windows:hook"}, nil, "bash"},
		{"copilot powershell", agenthook.AgentCopilot, map[string]any{"bash": `run 'file#tag:hook'`, "powershell": "& run # windows:hook"}, nil, "windows"},
		{"hermes", agenthook.AgentHermes, map[string]any{"command": "run # hermes:hook"}, nil, "hermes"},
		{"bare tag", agenthook.AgentCursor, map[string]any{"_managedBy": " manager "}, nil, "manager"},
		{"script", agenthook.AgentPi, map[string]any{"command": "run # other:hook", "_managedBy": "other"}, nil, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := agenthook.ManagedBy(tt.agent, tt.hook, tt.group)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("antigravity platform shell", func(t *testing.T) {
		got, err := agenthook.ManagedBy(agenthook.AgentAgy, map[string]any{"command": "run # other:hook"}, nil)
		require.NoError(t, err)
		if runtime.GOOS == "windows" {
			assert.Empty(t, got)
		} else {
			assert.Equal(t, "other", got)
		}
	})

	_, err := agenthook.ManagedBy("unknown", nil, nil)
	assert.ErrorContains(t, err, "unsupported agent hook integration")
}

func TestHermesManagedByMatchesForeignReport(t *testing.T) {
	for _, tt := range []struct{ tag, want string }{
		{"42", "42"}, {"true", "true"}, {"~", "null"}, {"owner:hook", "owner"}, {`"42"`, "42"}, {"!tool owner:hook", "owner"}, {"!!binary b3duZXI6aG9vaw==", "owner"},
	} {
		t.Run(tt.tag, func(t *testing.T) {
			data := []byte("hooks:\n  pre_tool_call:\n    - command: marker\n      _managedBy: " + tt.tag + "\n")
			var config struct {
				Hooks map[string][]map[string]any `yaml:"hooks"`
			}
			require.NoError(t, yaml.Unmarshal(data, &config))
			manager, err := agenthook.ManagedBy(agenthook.AgentHermes, config.Hooks["pre_tool_call"][0], nil)
			require.NoError(t, err)
			assert.Equal(t, tt.want, manager)

			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, data, 0o600))
			result, err := agenthook.PlanUninstall(agenthook.AgentHermes, agenthook.InstallOptions{ConfigPath: path, Marker: "marker"})
			require.ErrorIs(t, err, agenthook.ErrForeignHook)
			require.Len(t, result.Foreign, 1)
			assert.Equal(t, manager, result.Foreign[0].ManagedBy)
		})
	}
}
