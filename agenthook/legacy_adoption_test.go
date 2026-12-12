package agenthook

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckMatchingLegacyHooks(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, tc := range []struct {
		name, handlers string
		state          CheckState
		count          int
	}{
		{"multiple matching paths", `{"type":"command","command":"/old/one agent-hook run --source shared-agent-hook-test"},{"type":"command","command":"/old/two agent-hook run --source shared-agent-hook-test"}`, CheckOutdated, 2},
		{"foreign alongside match", `{"type":"command","command":"/old/one agent-hook run --source shared-agent-hook-test"},{"type":"command","command":"/old/two agent-hook other --source shared-agent-hook-test"}`, CheckForeign, 1},
		{"managed by another tool", `{"type":"command","command":"/old/one agent-hook run --source shared-agent-hook-test","_managedBy":"other:hook"}`, CheckForeign, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", dir)
			path := filepath.Join(dir, "settings.json")
			config := []byte(`{"hooks":{"SessionStart":[{"hooks":[` + tc.handlers + `]}]}}`)
			require.NoError(t, os.WriteFile(path, config, 0o600))
			opts := claudeOptions(path)
			opts.AdoptMatchingArguments = true
			opts.ReplaceMoved = true
			result, err := Check(t.Context(), AgentClaude, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.state, result.State, result.Reason)
			assert.Equal(t, tc.count, result.HookCount)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, config, after)
			assert.NoFileExists(t, ownershipPath(path))
		})
	}
}

func TestAdoptionPreservesOtherSidecarRecords(t *testing.T) {
	t.Chdir(t.TempDir())
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/old/one agent-hook run --source shared-agent-hook-test"},{"type":"command","command":"/old/two agent-hook run --source shared-agent-hook-test"},{"type":"command","command":"other unrelated-marker","_managedBy":"other:hook"}`)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(path))
	sidecar := ownershipPath(path)
	require.NoError(t, os.WriteFile(sidecar, []byte(`{"version":1,"owned":{"unrelated-marker":["other-hash"]}}`), 0o600))
	opts := claudeOptions(path)
	opts.AdoptMatchingArguments = true
	opts.ReplaceMoved = true
	before, err := os.ReadFile(sidecar)
	require.NoError(t, err)
	check, err := Check(t.Context(), AgentClaude, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckOutdated, check.State, check.Reason)
	after, err := os.ReadFile(sidecar)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	_, err = Install(AgentClaude, opts)
	require.NoError(t, err)
	data, err := os.ReadFile(sidecar)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"unrelated-marker"`)
	assert.Contains(t, string(data), `"other-hash"`)
	config, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(config), `other unrelated-marker`)
	assert.Contains(t, string(config), `other:hook`)
	_, err = Uninstall(AgentClaude, InstallOptions{ConfigPath: path, Marker: testMarker})
	require.NoError(t, err)
	data, err = os.ReadFile(sidecar)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"unrelated-marker"`)
	assert.Contains(t, string(data), `"other-hash"`)
}

func TestAdoptMatchingLegacyHooks(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"'/old path/example' agent-hook run --source shared-agent-hook-test"},{"type":"command","command":"/other/example agent-hook run --source 'shared-agent-hook-test'"}`)
	opts := claudeOptions(path)
	opts.AdoptMatchingArguments = true
	opts.ReplaceMoved = true
	result, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.True(t, result.Changed)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "/old path/example")
	assert.NotContains(t, string(data), "/other/example")
	assert.Contains(t, string(data), "/opt/example")
	assert.FileExists(t, ownershipPath(path))
}

func TestAdoptionRefusesForeignAndRecordedHooks(t *testing.T) {
	for _, tc := range []struct {
		name, handlers string
		record         bool
	}{
		{"foreign alongside match", `{"type":"command","command":"old agent-hook run --source shared-agent-hook-test"},{"type":"command","command":"old agent-hook other --source shared-agent-hook-test"}`, false},
		{"other manager", `{"type":"command","command":"old agent-hook run --source shared-agent-hook-test","_managedBy":"other:hook"}`, false},
		{"existing record", `{"type":"command","command":"old agent-hook run --source shared-agent-hook-test"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeForeignClaudeConfig(t, tc.handlers)
			if tc.record {
				require.NoError(t, os.WriteFile(ownershipPath(path), []byte(`{"version":1,"owned":{"--source shared-agent-hook-test":[]}}`), 0o600))
			}
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			opts := claudeOptions(path)
			opts.AdoptMatchingArguments = true
			_, err = Install(AgentClaude, opts)
			require.ErrorIs(t, err, ErrForeignHook)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestUninstallRetainsUnrecordedIdenticalHookWithoutAdoption(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/opt/example agent-hook run --source shared-agent-hook-test"}`)
	require.NoError(t, os.WriteFile(ownershipPath(path), []byte(`{"version":1,"owned":{"--source shared-agent-hook-test":["another-hash"]}}`), 0o600))
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	_, err = Uninstall(AgentClaude, claudeOptions(path))
	require.ErrorIs(t, err, ErrForeignHook)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestRetryAfterInterruptedAdoption(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/old/one agent-hook run --source shared-agent-hook-test"},{"type":"command","command":"/old/two agent-hook run --source shared-agent-hook-test"}`)
	opts := claudeOptions(path)
	opts.AdoptMatchingArguments = true
	opts.ReplaceMoved = true
	plan, err := PlanInstall(AgentClaude, opts)
	require.NoError(t, err)
	assert.Contains(t, string(plan.state.interim), entryHash("SessionStart", "", nestedText(map[string]any{"command": "/old/one agent-hook run --source shared-agent-hook-test"}).print()))
	require.NoError(t, plan.state.write(plan.state.before, plan.state.interim))
	_, err = Install(AgentClaude, opts)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "/old/one")
	assert.NotContains(t, string(data), "/old/two")
}

func TestAdoptMatchingArgumentsAcrossProfiles(t *testing.T) {
	for _, agent := range []Agent{AgentCursor, AgentCopilot, AgentHermes, AgentAgy} {
		t.Run(string(agent), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config")
			opts := InstallOptions{ConfigPath: path, Command: "/new/hook " + testMarker, Marker: testMarker, Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true}
			_, err := Install(agent, opts)
			require.NoError(t, err)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			old := strings.ReplaceAll(string(data), "/new/hook", "/old/hook")
			require.NotEqual(t, string(data), old)
			require.NoError(t, os.WriteFile(path, []byte(old), 0o600))
			require.NoError(t, os.Remove(ownershipPath(path)))
			_, err = Install(agent, opts)
			require.NoError(t, err)
			data, err = os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, string(data), "/old/hook")
			assert.Contains(t, string(data), "/new/hook")
		})
	}
}

func TestAdoptionArgumentSafety(t *testing.T) {
	for _, tc := range []struct {
		name, handler string
		foreign       bool
	}{
		{"bare executable", `{"type":"command","command":"example agent-hook run --source shared-agent-hook-test"}`, false},
		{"quoted executable", `{"type":"command","command":"'/old path/example' agent-hook run --source shared-agent-hook-test"}`, false},
		{"quoted argument", `{"type":"command","command":"example agent-hook run --source 'shared-agent-hook-test'"}`, false},
		{"exec form", `{"type":"command","command":"/old/example","args":["agent-hook","run","--source","shared-agent-hook-test"]}`, false},
		{"different argument", `{"type":"command","command":"example agent-hook other --source shared-agent-hook-test"}`, true},
		{"different boundary", `{"type":"command","command":"example agent-hook 'run --source' shared-agent-hook-test"}`, true},
		{"dynamic argument", `{"type":"command","command":"example agent-hook run --source shared-agent-hook-test \"$HOME\""}`, true},
		{"malformed command", `{"type":"command","command":"example agent-hook run --source shared-agent-hook-test '"}`, true},
		{"windows variant", `{"type":"command","command":"example agent-hook run --source shared-agent-hook-test","commandWindows":"example agent-hook run --source shared-agent-hook-test"}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeForeignClaudeConfig(t, tc.handler)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			opts := claudeOptions(path)
			opts.AdoptMatchingArguments = true
			opts.ReplaceMoved = true
			_, err = Install(AgentClaude, opts)
			if tc.foreign {
				require.ErrorIs(t, err, ErrForeignHook)
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, before, after)
			} else {
				require.NoError(t, err)
				_, err = Uninstall(AgentClaude, opts)
				require.NoError(t, err)
			}
		})
	}
}

func TestAdoptionQuotedMarkerAndUnrelatedCommand(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"old agent-hook run --source shared-agent-hook-\"test\""},{"type":"command","command":"/other/tool agent-hook run --source shared-agent-hook-other"},{"type":"command","command":"unrelated '"}`)
	opts := claudeOptions(path)
	plan, err := PlanInstall(AgentClaude, opts)
	require.NoError(t, err)
	assert.Contains(t, string(plan.Data), `shared-agent-hook-\"test\"`)
	opts.AdoptMatchingArguments = true
	opts.ReplaceMoved = true
	_, err = Install(AgentClaude, opts)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), `shared-agent-hook-\"test\"`)
	assert.Contains(t, string(data), `/other/tool`)
	_, err = Uninstall(AgentClaude, opts)
	require.NoError(t, err)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `/other/tool`)
	assert.Contains(t, string(data), `unrelated`)
	assert.NotContains(t, string(data), `/opt/example`)
}

func TestAdoptionDirectVariants(t *testing.T) {
	for _, tc := range []struct {
		name, old, desired string
		match              bool
	}{
		{"both variants", `{"bash":"old shared-agent-hook-test","powershell":"old shared-agent-hook-test"}`, `{"bash":"new shared-agent-hook-test","powershell":"new shared-agent-hook-test"}`, true},
		{"missing powershell", `{"bash":"old shared-agent-hook-test"}`, `{"bash":"new shared-agent-hook-test","powershell":"new shared-agent-hook-test"}`, false},
		{"different powershell", `{"bash":"old shared-agent-hook-test","powershell":"old other shared-agent-hook-test"}`, `{"bash":"new shared-agent-hook-test","powershell":"new shared-agent-hook-test"}`, false},
		{"extra command", `{"command":"old other","bash":"old shared-agent-hook-test"}`, `{"bash":"new shared-agent-hook-test"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var old, desired map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.old), &old))
			require.NoError(t, json.Unmarshal([]byte(tc.desired), &desired))
			owner := &ownership{marker: "shared-agent-hook-test", matchArgs: true}
			owner.adopt("event", "", directText(desired))
			assert.Equal(t, tc.match, owner.previouslyOwned("event", "", directText(old), old, nil))
		})
	}
}

func TestAdoptionAgyScopeAndCheck(t *testing.T) {
	for _, tc := range []struct {
		name, group, matcher string
		want                 CheckState
	}{
		{"matching group and matcher", "marker", "run_command", CheckOutdated},
		{"other group", "other", "run_command", CheckForeign},
		{"other matcher", "marker", "other", CheckForeign},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workspace := t.TempDir()
			path := filepath.Join(workspace, ".agents", "hooks.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			config := fmt.Sprintf(`{%q:{"PreToolUse":[{"matcher":%q,"hooks":[{"type":"command","command":"/old/tool marker"}]}]}}`, tc.group, tc.matcher)
			require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
			opts := InstallOptions{WorkspaceDir: workspace, ConfigPath: path, Command: "/new/tool marker", Marker: "marker", Hooks: []Hook{{Event: EventPreToolUse, Matcher: ToolBash}}, AdoptMatchingArguments: true}
			check, err := Check(t.Context(), AgentAgy, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, check.State, check.Reason)
			_, err = Install(AgentAgy, opts)
			if tc.want == CheckForeign {
				require.ErrorIs(t, err, ErrForeignHook)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestAdoptionCursorCheck(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	opts := InstallOptions{ConfigPath: path, Command: "/new/tool marker", Marker: "marker", Hooks: []Hook{{Event: EventSessionStart}}}
	_, err := Install(AgentCursor, opts)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(strings.ReplaceAll(string(data), "/new/tool", "/old/tool")), 0o600))
	require.NoError(t, os.Remove(ownershipPath(path)))
	check, err := Check(t.Context(), AgentCursor, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckForeign, check.State)
	opts.AdoptMatchingArguments = true
	check, err = Check(t.Context(), AgentCursor, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckUnknown, check.State)
}

func TestAdoptionScriptProfilesIgnoreOption(t *testing.T) {
	for _, agent := range []Agent{AgentPi, AgentOpenCode, AgentOmp} {
		for _, enabled := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/%t", agent, enabled), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "hook.js")
				opts := InstallOptions{ConfigPath: path, Executable: "/old/tool", Arguments: []string{"marker"}, Marker: "marker", Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: enabled}
				_, err := Install(agent, opts)
				require.NoError(t, err)
				opts.Executable = "/new/tool"
				_, err = Install(agent, opts)
				require.NoError(t, err)
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Contains(t, string(data), "/new/tool")
				assert.NotContains(t, string(data), "/old/tool")
				check, err := Check(t.Context(), agent, opts)
				require.NoError(t, err)
				assert.Equal(t, CheckUnknown, check.State)
			})
		}
	}
}

func TestAdoptionKeepsRawMarkerOnParseFailure(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"old marker '"}`)
	opts := InstallOptions{ConfigPath: path, Command: "new marker '", Marker: "marker", Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true}
	_, err := Install(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	owner := &ownership{marker: "marker", matchArgs: true}
	text := nestedText(map[string]any{"command": "old marker '"})
	owner.adopt("SessionStart", "", text)
	assert.True(t, owner.previouslyOwned("SessionStart", "", text, nil, nil))
}

func TestAdoptionPreservedQuotedHookUninstalls(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable stub")
	}
	dir := t.TempDir()
	old := filepath.Join(dir, "old")
	require.NoError(t, os.WriteFile(old, []byte("#!/bin/sh\n"), 0o700))
	path := writeForeignClaudeConfig(t, fmt.Sprintf(`{"type":"command","command":%q}`, old+` agent-hook run --source 'shared-agent-hook-test'`))
	opts := claudeOptions(path)
	opts.AdoptMatchingArguments = true
	result, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.Contains(t, string(result.Data), old)
	_, err = Uninstall(AgentClaude, opts)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), old)
}

func TestAdoptionUnverifiableArguments(t *testing.T) {
	for _, tc := range []struct{ name, old, desired string }{
		{"same dynamic argument", `old marker "$HOME"`, `new marker "$HOME"`},
		{"both malformed", `old marker '`, `new marker '`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeForeignClaudeConfig(t, fmt.Sprintf(`{"type":"command","command":%q}`, tc.old))
			opts := InstallOptions{ConfigPath: path, Command: tc.desired, Marker: "marker", Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true}
			_, err := Install(AgentClaude, opts)
			require.ErrorIs(t, err, ErrForeignHook)
		})
	}
}

func TestAdoptionLeavesUnmarkedSameArguments(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/other/tool --start"},{"type":"command","command":"/old/my-marker --start"}`)
	opts := InstallOptions{ConfigPath: path, Command: "/new/my-marker --start", Marker: "my-marker", Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true, ReplaceMoved: true}
	_, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	_, err = Uninstall(AgentClaude, opts)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "/other/tool --start")
	assert.NotContains(t, string(data), "/old/my-marker")
	assert.NotContains(t, string(data), "/new/my-marker")
}

func TestAdoptionAfterPublishedConfig(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/old/one agent-hook run --source shared-agent-hook-test"}`)
	opts := claudeOptions(path)
	opts.AdoptMatchingArguments, opts.ReplaceMoved = true, true
	plan, err := PlanInstall(AgentClaude, opts)
	require.NoError(t, err)
	require.NoError(t, plan.state.write(plan.state.before, plan.state.interim))
	require.NoError(t, os.WriteFile(path, plan.Data, 0o600))
	_, err = Install(AgentClaude, opts)
	require.NoError(t, err)
}

func TestAdoptionNestedWindowsVariants(t *testing.T) {
	for _, tc := range []struct {
		name  string
		old   map[string]any
		match bool
	}{
		{"both match", map[string]any{"command": "old marker", "commandWindows": "old marker"}, true},
		{"missing", map[string]any{"command": "old marker"}, false},
		{"different", map[string]any{"command": "old marker", "commandWindows": "old other marker"}, false},
		{"empty", map[string]any{"command": "old marker", "commandWindows": ""}, false},
		{"nonstring", map[string]any{"command": "old marker", "commandWindows": 1}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owner := &ownership{marker: "marker", matchArgs: true}
			owner.adopt("event", "", nestedText(map[string]any{"command": "new marker", "commandWindows": "new marker"}))
			assert.Equal(t, tc.match, owner.previouslyOwned("event", "", nestedText(tc.old), tc.old, nil))
		})
	}
}

func TestAdoptLegacyHookAlongsideRecordedHook(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/old/one agent-hook run --source shared-agent-hook-test"},{"type":"command","command":"/old/two agent-hook run --source shared-agent-hook-test"}`)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(path))
	first := entryHash("SessionStart", "", nestedText(map[string]any{"command": "/old/one agent-hook run --source shared-agent-hook-test"}).print())
	sidecar := fmt.Sprintf(`{"version":1,"owned":{"%s":["%s"]}}`, testMarker, first)
	require.NoError(t, os.WriteFile(ownershipPath(path), []byte(sidecar), 0o600))
	opts := claudeOptions(path)
	opts.AdoptMatchingArguments = true
	opts.ReplaceMoved = true
	check, err := Check(t.Context(), AgentClaude, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckOutdated, check.State, check.Reason)
	assert.Equal(t, 2, check.HookCount)
	plan, err := PlanInstall(AgentClaude, opts)
	require.NoError(t, err)
	require.NoError(t, plan.state.write(plan.state.before, plan.state.interim))
	_, err = Install(AgentClaude, opts)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "/old/")
	assert.Contains(t, string(data), "/opt/example")
	_, err = Install(AgentClaude, opts)
	require.NoError(t, err)
	_, err = Uninstall(AgentClaude, opts)
	require.NoError(t, err)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), testMarker)
}

func TestRecordedAndLegacyHooksRespectOwnershipBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, record, manager string
	}{
		{"empty record", "", ""},
		{"other manager", "recorded", `,"_managedBy":"other:hook"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeForeignClaudeConfig(t, `{"type":"command","command":"/old/one agent-hook run --source shared-agent-hook-test"},{"type":"command","command":"/old/two agent-hook run --source shared-agent-hook-test"`+tc.manager+`}`)
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(path))
			var hashes []string
			if tc.record != "" {
				hashes = []string{entryHash("SessionStart", "", nestedText(map[string]any{"command": "/old/one agent-hook run --source shared-agent-hook-test"}).print())}
			} else {
				hashes = []string{}
			}
			data, err := json.Marshal(map[string]any{"version": 1, "owned": map[string][]string{testMarker: hashes}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(ownershipPath(path), data, 0o600))
			opts := claudeOptions(path)
			opts.AdoptMatchingArguments = true
			opts.ReplaceMoved = true
			check, err := Check(t.Context(), AgentClaude, opts)
			require.NoError(t, err)
			assert.Equal(t, CheckForeign, check.State, check.Reason)
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			_, err = Install(AgentClaude, opts)
			require.ErrorIs(t, err, ErrForeignHook)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after)
			_, err = Uninstall(AgentClaude, opts)
			require.ErrorIs(t, err, ErrForeignHook)
			after, err = os.ReadFile(path)
			require.NoError(t, err)
			assert.Contains(t, string(after), "/old/two")
		})
	}
}
