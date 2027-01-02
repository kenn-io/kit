package agenthook

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func withClaudeProfile(t *testing.T, goos string) {
	t.Helper()
	original := profiles[AgentClaude]
	profiles[AgentClaude] = claudeProfileForOS(goos)
	t.Cleanup(func() { profiles[AgentClaude] = original })
}

func TestClaudeShellMatcherByOS(t *testing.T) {
	assert.Equal(t, "Bash", claudeProfileForOS("linux").shellTool)
	assert.Equal(t, "Bash", claudeProfileForOS("darwin").shellTool)
	assert.Equal(t, "Bash|PowerShell", claudeProfileForOS("windows").shellTool)
	assert.Equal(t, "Bash", claudeProfileForOS("windows").formerShellTool)
}

func TestClaudeWindowsShellMatcherInstallCheckAndUpgrade(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	dir, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	path := filepath.Join(dir, "settings.json")

	opts := InstallOptions{
		WorkspaceDir: workspace,
		ConfigPath:   path,
		Executable:   executable,
		Arguments:    []string{"--source", "claude-win-test"},
		Marker:       "--source claude-win-test",
		Hooks: []Hook{
			{Event: EventPreToolUse, Matcher: ToolBash},
			{Event: EventPostToolUse, Matcher: ToolBash},
		},
	}

	// Simulate an existing install written by an earlier kit version with matcher "Bash".
	withClaudeProfile(t, "linux")
	oldInstall, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.True(t, oldInstall.Changed)
	assert.Contains(t, string(oldInstall.Data), `"matcher": "Bash"`)
	assert.NotContains(t, string(oldInstall.Data), `"Bash|PowerShell"`)

	// Under the Windows profile, Check flags the old matcher as outdated and
	// Install upgrades it in-place to Bash|PowerShell.
	withClaudeProfile(t, "windows")
	check, err := Check(t.Context(), AgentClaude, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckOutdated, check.State, check.Reason)
	assert.Equal(t, 2, check.HookCount)

	upgraded, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.True(t, upgraded.Changed)

	var root map[string]any
	require.NoError(t, json.Unmarshal(upgraded.Data, &root))
	hooks := root["hooks"].(map[string]any)
	for _, event := range []string{"PreToolUse", "PostToolUse"} {
		entries := hooks[event].([]any)
		require.Len(t, entries, 1)
		assert.Equal(t, "Bash|PowerShell", entries[0].(map[string]any)["matcher"])
	}

	again, err := PlanInstall(AgentClaude, opts)
	require.NoError(t, err)
	assert.False(t, again.Changed)

	check, err = Check(t.Context(), AgentClaude, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckOK, check.State, check.Reason)
	assert.Equal(t, 2, check.HookCount)

	// Explicit Bash|PowerShell collides with ToolBash on Windows.
	dupOpts := opts
	dupOpts.Hooks = []Hook{
		{Event: EventPreToolUse, Matcher: ToolBash},
		{Event: EventPreToolUse, Matcher: "Bash|PowerShell"},
	}
	_, err = PlanInstall(AgentClaude, dupOpts)
	require.ErrorContains(t, err, "duplicate PreToolUse hook matcher")
}

func TestClaudeWindowsAdoptsUnrecordedBashMatcher(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	dir, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	path := filepath.Join(dir, "settings.json")

	opts := InstallOptions{
		WorkspaceDir: workspace,
		ConfigPath:   path,
		Executable:   executable,
		Arguments:    []string{"--source", "claude-win-unrecorded"},
		Marker:       "--source claude-win-unrecorded",
		Hooks:        []Hook{{Event: EventPreToolUse, Matcher: ToolBash}},
	}

	// Write an unrecorded config with the legacy "Bash" matcher and no sidecar.
	withClaudeProfile(t, "linux")
	planned, err := PlanInstall(AgentClaude, opts)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, planned.Data, 0o600))

	withClaudeProfile(t, "windows")
	check, err := Check(t.Context(), AgentClaude, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckOutdated, check.State, check.Reason)
	assert.Equal(t, 1, check.HookCount)

	// Uninstall can remove the unrecorded legacy entry directly.
	uninstalled, err := PlanUninstall(AgentClaude, opts)
	require.NoError(t, err)
	assert.True(t, uninstalled.Changed)
	assert.NotContains(t, string(uninstalled.Data), opts.Marker)

	// Install upgrades it in-place without requiring --replace.
	upgraded, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.True(t, upgraded.Changed)
	assert.Contains(t, string(upgraded.Data), `"matcher": "Bash|PowerShell"`)

	// An unrecorded "Bash" hook declaring another manager is still foreign,
	// whether _managedBy is on the handler or on the enclosing group.
	for _, tc := range []struct {
		name, from, to string
	}{
		{"handler _managedBy", `"type": "command"`, `"type": "command", "_managedBy": "other:entry"`},
		{"group _managedBy", `"matcher": "Bash"`, `"matcher": "Bash", "_managedBy": "other:group"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			foreignPath := filepath.Join(t.TempDir(), "settings.json")
			foreignConfig := strings.Replace(string(planned.Data), tc.from, tc.to, 1)
			require.NoError(t, os.WriteFile(foreignPath, []byte(foreignConfig), 0o600))
			foreignOpts := opts
			foreignOpts.ConfigPath = foreignPath
			res, err := Install(AgentClaude, foreignOpts)
			require.ErrorIs(t, err, ErrForeignHook)
			require.Len(t, res.Foreign, 1)
			assert.Equal(t, "Bash", res.Foreign[0].Matcher)
		})
	}
}

func TestClaudeWindowsUninstallsRecordedBashMatcher(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	dir, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	path := filepath.Join(dir, "settings.json")

	opts := InstallOptions{
		WorkspaceDir: workspace,
		ConfigPath:   path,
		Executable:   executable,
		Arguments:    []string{"--source", "claude-win-recorded-uninstall"},
		Marker:       "--source claude-win-recorded-uninstall",
		Hooks:        []Hook{{Event: EventPreToolUse, Matcher: ToolBash}},
	}

	withClaudeProfile(t, "linux")
	_, err = Install(AgentClaude, opts)
	require.NoError(t, err)

	withClaudeProfile(t, "windows")
	removed, err := Uninstall(AgentClaude, opts)
	require.NoError(t, err)
	assert.True(t, removed.Changed)
	assert.NotContains(t, string(removed.Data), opts.Marker)
}

func TestClaudeWindowsAdoptMatchingArgumentsWithPartialRecord(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	dir, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	path := filepath.Join(dir, "settings.json")

	// Record only SessionStart in the sidecar.
	withClaudeProfile(t, "windows")
	_, err = Install(AgentClaude, InstallOptions{
		WorkspaceDir: workspace,
		ConfigPath:   path,
		Executable:   executable,
		Arguments:    []string{"--source", "claude-win-partial"},
		Marker:       "--source claude-win-partial",
		Hooks:        []Hook{{Event: EventSessionStart}},
	})
	require.NoError(t, err)

	// Add an unrecorded legacy "Bash" PreToolUse hook from an older binary path.
	oldBin := filepath.Join(t.TempDir(), filepath.Base(executable))
	withClaudeProfile(t, "linux")
	legacyPlan, err := PlanInstall(AgentClaude, InstallOptions{
		ConfigPath: filepath.Join(t.TempDir(), "settings.json"),
		Executable: oldBin,
		Arguments:  []string{"--source", "claude-win-partial"},
		Marker:     "--source claude-win-partial",
		Hooks:      []Hook{{Event: EventPreToolUse, Matcher: ToolBash}},
	})
	require.NoError(t, err)
	var currentRoot, legacyRoot map[string]any
	currentData, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(currentData, &currentRoot))
	require.NoError(t, json.Unmarshal(legacyPlan.Data, &legacyRoot))
	currentRoot["hooks"].(map[string]any)["PreToolUse"] = legacyRoot["hooks"].(map[string]any)["PreToolUse"]
	merged, err := json.Marshal(currentRoot)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, merged, 0o600))

	withClaudeProfile(t, "windows")
	opts := InstallOptions{
		WorkspaceDir: workspace,
		ConfigPath:   path,
		Executable:   executable,
		Arguments:    []string{"--source", "claude-win-partial"},
		Marker:       "--source claude-win-partial",
		Hooks: []Hook{
			{Event: EventSessionStart},
			{Event: EventPreToolUse, Matcher: ToolBash},
		},
	}

	// Without AdoptMatchingArguments, the unrecorded Bash hook is foreign.
	check, err := Check(t.Context(), AgentClaude, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckForeign, check.State, check.Reason)
	_, err = Install(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)

	// With AdoptMatchingArguments, Check sees outdated, Uninstall removes it,
	// and Install upgrades it in-place to Bash|PowerShell.
	opts.AdoptMatchingArguments = true
	check, err = Check(t.Context(), AgentClaude, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckOutdated, check.State, check.Reason)

	uninstalled, err := PlanUninstall(AgentClaude, opts)
	require.NoError(t, err)
	assert.True(t, uninstalled.Changed)
	assert.NotContains(t, string(uninstalled.Data), opts.Marker)

	upgraded, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.True(t, upgraded.Changed)
	assert.Contains(t, string(upgraded.Data), `"matcher": "Bash|PowerShell"`)
	assert.NotContains(t, string(upgraded.Data), `"matcher": "Bash"`)

	if runtime.GOOS == "windows" {
		// On Windows, also verify adopting an older shell-string Bash entry
		// written before exec-form hooks existed.
		shellDir := t.TempDir()
		t.Setenv("CLAUDE_CONFIG_DIR", shellDir)
		shellPath := filepath.Join(shellDir, "settings.json")
		cmds, err := BuildCommand(executable, "--source", "claude-win-shell-legacy")
		require.NoError(t, err)
		shellJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PreToolUse": []any{map[string]any{
					"matcher": "Bash",
					"hooks":   []any{map[string]any{"type": "command", "command": cmds.POSIX}},
				}},
			},
		})
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(shellPath, shellJSON, 0o600))
		shellOpts := InstallOptions{
			WorkspaceDir: workspace,
			ConfigPath:   shellPath,
			Executable:   executable,
			Arguments:    []string{"--source", "claude-win-shell-legacy"},
			Marker:       "--source claude-win-shell-legacy",
			Hooks:        []Hook{{Event: EventPreToolUse, Matcher: ToolBash}},
		}
		res, err := Install(AgentClaude, shellOpts)
		require.NoError(t, err)
		assert.True(t, res.Changed)
		assert.Contains(t, string(res.Data), `"matcher": "Bash|PowerShell"`)
	}
}

type claudeToolRecorder struct {
	NoopHandler
	toolName  string
	toolInput string
}

func (r *claudeToolRecorder) PreToolUse(_ context.Context, in PreToolUseInput) (PreToolUseOutput, error) {
	r.toolName, r.toolInput = in.ToolName, string(in.ToolInput)
	return PreToolUseOutput{
		PermissionDecision:       PermissionDecisionDeny,
		PermissionDecisionReason: "blocked",
	}, nil
}

func (r *claudeToolRecorder) PostToolUse(_ context.Context, in PostToolUseInput) (PostToolUseOutput, error) {
	r.toolName, r.toolInput = in.ToolName, string(in.ToolInput)
	return PostToolUseOutput{UpdatedToolOutput: json.RawMessage(`"[redacted]"`)}, nil
}

func (r *claudeToolRecorder) PostToolUseFailure(_ context.Context, in PostToolUseFailureInput) (PostToolUseFailureOutput, error) {
	r.toolName, r.toolInput = in.ToolName, string(in.ToolInput)
	return PostToolUseFailureOutput{}, nil
}

func (r *claudeToolRecorder) PermissionRequest(_ context.Context, in PermissionRequestInput) (PermissionRequestOutput, error) {
	r.toolName, r.toolInput = in.ToolName, string(in.ToolInput)
	return PermissionRequestOutput{}, nil
}

func TestHandleNormalizesClaudePowerShellTool(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		wantOut string
	}{
		{
			name:    "PreToolUse",
			payload: `{"session_id":"s1","hook_event_name":"PreToolUse","tool_name":"PowerShell","tool_input":{"command":"git status"}}`,
			wantOut: `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"blocked"}}`,
		},
		{
			name:    "PostToolUse",
			payload: `{"session_id":"s1","hook_event_name":"PostToolUse","tool_name":"PowerShell","tool_input":{"command":"git status"},"tool_response":{"stdout":"ok"}}`,
			wantOut: `{"hookSpecificOutput":{"hookEventName":"PostToolUse","updatedToolOutput":{"interrupted":false,"isImage":false,"stderr":"","stdout":"[redacted]"}}}`,
		},
		{
			name:    "PostToolUseFailure",
			payload: `{"session_id":"s1","hook_event_name":"PostToolUseFailure","tool_name":"PowerShell","tool_input":{"command":"git status"},"error":"exit 1"}`,
			wantOut: `{}`,
		},
		{
			name:    "PermissionRequest",
			payload: `{"session_id":"s1","hook_event_name":"PermissionRequest","tool_name":"PowerShell","tool_input":{"command":"git status"}}`,
			wantOut: `{}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			rec := &claudeToolRecorder{}
			err := Handle(t.Context(), AgentClaude, strings.NewReader(tc.payload), &out, rec)
			require.NoError(t, err)
			assert.Equal(t, ToolBash, rec.toolName)
			assert.JSONEq(t, `{"command":"git status"}`, rec.toolInput)
			assert.JSONEq(t, tc.wantOut, out.String())
		})
	}
}
