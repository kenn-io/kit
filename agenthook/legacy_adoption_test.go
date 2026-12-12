package agenthook

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"
)

func TestRetryAfterInterruptedAdoption(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/old/one/example agent-hook run --source shared-agent-hook-test"},{"type":"command","command":"/old/two/example agent-hook run --source shared-agent-hook-test"}`)
	opts := claudeOptions(path)
	opts.AdoptMatchingArguments = true
	opts.ReplaceMoved = true
	first := entryHash("SessionStart", "", nestedText(map[string]any{"command": "/old/one/example agent-hook run --source shared-agent-hook-test"}).print())
	second := entryHash("SessionStart", "", nestedText(map[string]any{"command": "/old/two/example agent-hook run --source shared-agent-hook-test"}).print())
	require.NoError(t, os.WriteFile(ownershipPath(path), []byte(fmt.Sprintf(`{"version":1,"owned":{%q:[%q]}}`, testMarker, first)), 0o600))
	original := writeAtomicFile
	var interim []byte
	var readErr error
	writeAtomicFile = func(target string, data []byte, options ...atomicfile.Option) error {
		if target == path {
			interim, readErr = os.ReadFile(ownershipPath(path))
			return errors.New("injected config write failure")
		}
		return original(target, data, options...)
	}
	t.Cleanup(func() { writeAtomicFile = original })
	_, err := Install(AgentClaude, opts)
	writeAtomicFile = original
	require.ErrorContains(t, err, "injected config write failure")
	require.NoError(t, readErr)
	assert.Contains(t, string(interim), first)
	assert.Contains(t, string(interim), second)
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
			if agent == AgentCursor {
				opts.AdoptMatchingArguments = false
				check, err := Check(t.Context(), agent, opts)
				require.NoError(t, err)
				assert.Equal(t, CheckForeign, check.State)
				opts.AdoptMatchingArguments = true
				check, err = Check(t.Context(), agent, opts)
				require.NoError(t, err)
				assert.Equal(t, CheckUnknown, check.State)
			}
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
		{"quoted marker", `{"type":"command","command":"example agent-hook run --source shared-agent-hook-\"test\""}`, false},
		{"exec form", `{"type":"command","command":"/old/example","args":["agent-hook","run","--source","shared-agent-hook-test"]}`, false},
		{"different argument", `{"type":"command","command":"example agent-hook other --source shared-agent-hook-test"}`, true},
		{"different boundary", `{"type":"command","command":"example agent-hook 'run --source' shared-agent-hook-test"}`, true},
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
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				var handler map[string]any
				require.NoError(t, json.Unmarshal([]byte(tc.handler), &handler))
				oldCommand, err := json.Marshal(handler["command"])
				require.NoError(t, err)
				assert.NotContains(t, string(after), string(oldCommand))
			}
		})
	}
	for _, tc := range []struct {
		name, old, desired string
		adopted            bool
	}{
		{"same dynamic argument", `/old/tool marker "$HOME"`, `/new/tool marker "$HOME"`, false},
		{"both malformed", `/old/tool marker '`, `/new/tool marker '`, false},
		{"identical malformed", `old marker '`, `old marker '`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeForeignClaudeConfig(t, fmt.Sprintf(`{"type":"command","command":%q}`, tc.old))
			opts := InstallOptions{ConfigPath: path, Command: tc.desired, Marker: "marker", Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true}
			_, err := Install(AgentClaude, opts)
			if tc.adopted {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, ErrForeignHook)
			}
		})
	}
}

func TestAdoptionCommandVariants(t *testing.T) {
	nested := func(entry map[string]any) hookText { return nestedText(entry) }
	for _, tc := range []struct {
		name, old, desired string
		text               func(map[string]any) hookText
		match              bool
	}{
		{"direct both", `{"bash":"/old/tool marker","powershell":"/old/tool marker"}`, `{"bash":"/new/tool marker","powershell":"/new/tool marker"}`, directText, true},
		{"direct missing powershell", `{"bash":"/old/tool marker"}`, `{"bash":"/new/tool marker","powershell":"/new/tool marker"}`, directText, false},
		{"direct different powershell", `{"bash":"/old/tool marker","powershell":"/old/tool other marker"}`, `{"bash":"/new/tool marker","powershell":"/new/tool marker"}`, directText, false},
		{"direct extra command", `{"command":"/old/tool other","bash":"/old/tool marker"}`, `{"bash":"/new/tool marker"}`, directText, false},
		{"nested both", `{"command":"/old/tool marker","commandWindows":"/old/tool marker"}`, `{"command":"/new/tool marker","commandWindows":"/new/tool marker"}`, nested, true},
		{"nested missing", `{"command":"/old/tool marker"}`, `{"command":"/new/tool marker","commandWindows":"/new/tool marker"}`, nested, false},
		{"nested different", `{"command":"/old/tool marker","commandWindows":"/old/tool other marker"}`, `{"command":"/new/tool marker","commandWindows":"/new/tool marker"}`, nested, false},
		{"nested empty", `{"command":"/old/tool marker","commandWindows":""}`, `{"command":"/new/tool marker","commandWindows":"/new/tool marker"}`, nested, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var old, desired map[string]any
			require.NoError(t, json.Unmarshal([]byte(tc.old), &old))
			require.NoError(t, json.Unmarshal([]byte(tc.desired), &desired))
			owner := &ownership{marker: "marker", matchArgs: true}
			owner.adopt("event", "", tc.text(desired))
			assert.Equal(t, tc.match, owner.previouslyOwned("event", "", tc.text(old), old, nil))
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
			if tc.want != CheckForeign {
				check, err := Check(t.Context(), AgentAgy, opts)
				require.NoError(t, err)
				assert.Equal(t, tc.want, check.State, check.Reason)
			}
			_, err := Install(AgentAgy, opts)
			if tc.want == CheckForeign {
				require.ErrorIs(t, err, ErrForeignHook)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestAdoptionPreservedQuotedHookUninstalls(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable stub")
	}
	dir := t.TempDir()
	old := filepath.Join(dir, "example")
	require.NoError(t, os.WriteFile(old, []byte("#!/bin/sh\n"), 0o700))
	path := writeForeignClaudeConfig(t, fmt.Sprintf(`{"type":"command","command":%q}`, old+` agent-hook run --source 'shared-agent-hook-test'`))
	opts := claudeOptions(path)
	opts.AdoptMatchingArguments = true
	result, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.Contains(t, string(result.Data), old)
	_, err = Uninstall(AgentClaude, InstallOptions{ConfigPath: path, Marker: opts.Marker})
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.NotContains(t, string(data), old)
}

func TestAdoptionLeavesUnmarkedSameArguments(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/other/tool --start"},{"type":"command","command":"unrelated '"},{"type":"command","command":"/old/my-marker/tool --start"}`)
	opts := InstallOptions{ConfigPath: path, Command: "/new/my-marker/tool --start", Marker: "my-marker", Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true, ReplaceMoved: true}
	_, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	_, err = Uninstall(AgentClaude, opts)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "/other/tool --start")
	assert.Contains(t, string(data), "unrelated '")
	assert.NotContains(t, string(data), "/old/my-marker/")
	assert.NotContains(t, string(data), "/new/my-marker/")
}

func TestAdoptLegacyHookAlongsideRecordedHook(t *testing.T) {
	for _, tc := range []struct {
		name, second, manager       string
		recordFirst, adopt, foreign bool
	}{
		{"adopt legacy", "/old/two/example", "", true, true, false},
		{"empty record", "/old/two/example", "", false, true, true},
		{"other manager", "/old/two/example", `,"_managedBy":"other:hook"`, true, true, true},
		{"identical unrecorded without adoption", "/opt/example", "", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			second := fmt.Sprintf(`{"type":"command","command":%q%s}`, tc.second+" agent-hook run --source shared-agent-hook-test", tc.manager)
			handlers := `{"type":"command","command":"/old/one/example agent-hook run --source shared-agent-hook-test"},` + second
			if !tc.adopt {
				handlers = second
			}
			path := writeForeignClaudeConfig(t, handlers)
			t.Setenv("CLAUDE_CONFIG_DIR", filepath.Dir(path))
			hashes := []string{}
			if tc.recordFirst {
				hashes = append(hashes, entryHash("SessionStart", "", nestedText(map[string]any{"command": "/old/one/example agent-hook run --source shared-agent-hook-test"}).print()))
			}
			data, err := json.Marshal(map[string]any{"version": 1, "owned": map[string][]string{testMarker: hashes, "unrelated-marker": {"other-hash"}}})
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(ownershipPath(path), data, 0o600))
			opts := claudeOptions(path)
			opts.AdoptMatchingArguments = tc.adopt
			opts.ReplaceMoved = true
			if !tc.foreign {
				check, err := Check(t.Context(), AgentClaude, opts)
				require.NoError(t, err)
				assert.Equal(t, CheckOutdated, check.State, check.Reason)
				assert.Equal(t, 2, check.HookCount)
			}
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			_, err = Install(AgentClaude, opts)
			if tc.foreign {
				require.ErrorIs(t, err, ErrForeignHook)
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, before, after)
				_, err = Uninstall(AgentClaude, opts)
				require.ErrorIs(t, err, ErrForeignHook)
				after, err = os.ReadFile(path)
				require.NoError(t, err)
				assert.Contains(t, string(after), tc.second)
				if !tc.adopt {
					assert.Equal(t, before, after)
				}
				return
			}
			require.NoError(t, err)
			data, err = os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, string(data), "/old/")
			assert.Contains(t, string(data), "/opt/example")
			data, err = os.ReadFile(ownershipPath(path))
			require.NoError(t, err)
			assert.Contains(t, string(data), `"unrelated-marker"`)
			assert.Contains(t, string(data), `"other-hash"`)
			_, err = Uninstall(AgentClaude, opts)
			require.NoError(t, err)
			data, err = os.ReadFile(path)
			require.NoError(t, err)
			assert.NotContains(t, string(data), testMarker)
			data, err = os.ReadFile(ownershipPath(path))
			require.NoError(t, err)
			assert.Contains(t, string(data), `"unrelated-marker"`)
			assert.Contains(t, string(data), `"other-hash"`)
		})
	}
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
				block, err := scriptBlock(data, path)
				require.NoError(t, err)
				var root map[string]any
				require.NoError(t, json.Unmarshal(block, &root))
				hooks := root["hooks"].(map[string]any)
				require.Len(t, hooks, 1)
				var groups []any
				for _, value := range hooks {
					groups = value.([]any)
				}
				handler := groups[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
				handler["command"] = `old mar"ker"`
				delete(handler, "args")
				encoded, err := json.Marshal(root)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(data), string(block), string(encoded), 1)), 0o600))
				_, err = Install(agent, opts)
				require.NoError(t, err)
				data, err = os.ReadFile(path)
				require.NoError(t, err)
				assert.Contains(t, string(data), `old mar\"ker\"`)
			})
		}
	}
}
