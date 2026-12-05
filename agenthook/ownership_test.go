package agenthook

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/atomicfile"
)

const foreignCommand = "example agent-hook attention-native claude start " + testMarker

func writeForeignClaudeConfig(t *testing.T, handler string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "settings.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"hooks":{"SessionStart":[{"hooks":[`+handler+`]}]}}`), 0o600))
	return path
}

func claudeOptions(path string) InstallOptions {
	return InstallOptions{
		ConfigPath: path,
		Executable: "/opt/example",
		Arguments:  []string{"agent-hook", "run", "--source", "shared-agent-hook-test"},
		Marker:     testMarker,
		Hooks:      []Hook{{Event: EventSessionStart}},
	}
}

func TestInstallLeavesHooksItDidNotWrite(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"`+foreignCommand+`"}`)
	before, err := os.ReadFile(path)
	require.NoError(t, err)

	result, err := Install(AgentClaude, claudeOptions(path))

	require.ErrorIs(t, err, ErrForeignHook)
	assert.False(t, result.Changed)
	assert.Equal(t, []ForeignHook{{Event: "SessionStart", Command: foreignCommand}}, result.Foreign)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, before, after)
	assert.NoFileExists(t, ownershipPath(path))
}

func TestForeignHooksNameTheirManager(t *testing.T) {
	for name, handler := range map[string]string{
		"command comment": `{"type":"command","command":"` + foreignCommand + ` # skillshare:kata"}`,
		"managed key":     `{"type":"command","command":"` + foreignCommand + `","_managedBy":"skillshare:kata"}`,
	} {
		t.Run(name, func(t *testing.T) {
			result, err := PlanInstall(AgentClaude, claudeOptions(writeForeignClaudeConfig(t, handler)))
			require.ErrorIs(t, err, ErrForeignHook)
			require.Len(t, result.Foreign, 1)
			assert.Equal(t, "skillshare", result.Foreign[0].ManagedBy)
		})
	}
}

func TestUninstallLeavesHooksItDidNotWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	_, err := Install(AgentClaude, claudeOptions(path))
	require.NoError(t, err)
	require.FileExists(t, ownershipPath(path))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	foreign := `"SessionStart": [{"hooks":[{"type":"command","command":"` + foreignCommand + `"}]},`
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(data), `"SessionStart": [`, foreign, 1)), 0o600))

	result, err := Uninstall(AgentClaude, path, testMarker)

	require.ErrorIs(t, err, ErrForeignHook)
	assert.True(t, result.Changed)
	assert.Equal(t, []ForeignHook{{Event: "SessionStart", Command: foreignCommand}}, result.Foreign)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), foreignCommand)
	assert.NotContains(t, string(data), "/opt/example")
	assert.NoFileExists(t, ownershipPath(path))
}

func TestReplaceForeignTakesHooksOver(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"`+foreignCommand+`"}`)
	opts := claudeOptions(path)
	takeOver := opts
	takeOver.ReplaceForeign = true

	result, err := Install(AgentClaude, takeOver)
	require.NoError(t, err)
	assert.True(t, result.Changed)
	assert.NotContains(t, string(result.Data), foreignCommand)

	result, err = Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.False(t, result.Changed)

	// A recorded hook follows the application to a new executable.
	opts.Executable = "/usr/local/bin/example"
	result, err = Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.True(t, result.Changed)
	assert.Contains(t, string(result.Data), "/usr/local/bin/example")
	assert.NotContains(t, string(result.Data), "/opt/example")
}

// writeUnrecordedClaudeConfig writes what Install would, with no record, and
// passes the config through edit first.
func writeUnrecordedClaudeConfig(t *testing.T, edit func(string) string) InstallOptions {
	t.Helper()
	opts := claudeOptions(filepath.Join(t.TempDir(), "settings.json"))
	planned, err := PlanInstall(AgentClaude, opts)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(opts.ConfigPath, []byte(edit(string(planned.Data))), 0o600))
	return opts
}

func TestInstallAdoptsIdenticalUnrecordedHooks(t *testing.T) {
	opts := writeUnrecordedClaudeConfig(t, func(s string) string { return s })

	result, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.False(t, result.Changed)
	require.FileExists(t, ownershipPath(opts.ConfigPath))

	result, err = Uninstall(AgentClaude, opts.ConfigPath, testMarker)
	require.NoError(t, err)
	assert.True(t, result.Changed)
	assert.NotContains(t, string(result.Data), testMarker)
	assert.NoFileExists(t, ownershipPath(opts.ConfigPath))
}

func TestUninstallWithCommandAdoptsIdenticalUnrecordedHooks(t *testing.T) {
	opts := writeUnrecordedClaudeConfig(t, func(s string) string { return s })

	_, err := Uninstall(AgentClaude, opts.ConfigPath, testMarker)
	require.ErrorIs(t, err, ErrForeignHook)
	result, err := UninstallWith(AgentClaude, opts)
	require.NoError(t, err)
	assert.NotContains(t, string(result.Data), testMarker)
}

func TestFormatsLeaveHooksTheyDidNotWrite(t *testing.T) {
	for _, tc := range []struct {
		agent  Agent
		file   string
		config string
	}{
		{AgentCursor, "hooks.json", `{"version":1,"hooks":{"stop":[{"command":"FOREIGN"}]}}`},
		{AgentHermes, "config.yaml", "hooks:\n  pre_verify:\n    - command: \"FOREIGN\"\n"},
		{AgentAgy, "hooks.json", `{"other":{"Stop":[{"type":"command","command":"FOREIGN"}]}}`},
	} {
		t.Run(string(tc.agent), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.file)
			config := []byte(strings.ReplaceAll(tc.config, "FOREIGN", foreignCommand))
			require.NoError(t, os.WriteFile(path, config, 0o600))
			opts := InstallOptions{ConfigPath: path, Command: "/opt/hook " + testMarker, Marker: testMarker, Hooks: []Hook{{Event: EventStop}}}

			result, err := Install(tc.agent, opts)
			require.ErrorIs(t, err, ErrForeignHook)
			require.Len(t, result.Foreign, 1)
			assert.Equal(t, foreignCommand, result.Foreign[0].Command)
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, config, data)

			result, err = Uninstall(tc.agent, path, testMarker)
			require.ErrorIs(t, err, ErrForeignHook)
			assert.False(t, result.Changed)
			assert.Len(t, result.Foreign, 1)

			takeOver := opts
			takeOver.ReplaceForeign = true
			result, err = Install(tc.agent, takeOver)
			require.NoError(t, err)
			assert.NotContains(t, string(result.Data), foreignCommand)
			result, err = Uninstall(tc.agent, path, testMarker)
			require.NoError(t, err)
			assert.NotContains(t, string(result.Data), testMarker)
		})
	}
}

func TestInstallNeverAdoptsHooksAnotherManagerDeclares(t *testing.T) {
	opts := writeUnrecordedClaudeConfig(t, func(s string) string {
		return strings.Replace(s, `"type": "command"`, `"_managedBy": "skillshare:example", "type": "command"`, 1)
	})

	result, err := Install(AgentClaude, opts)

	require.ErrorIs(t, err, ErrForeignHook)
	require.Len(t, result.Foreign, 1)
	assert.Equal(t, "skillshare", result.Foreign[0].ManagedBy)
}

func TestFailedConfigWriteKeepsTheOldRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	opts := claudeOptions(path)
	opts.Executable = "/opt/one"
	_, err := Install(AgentClaude, opts)
	require.NoError(t, err)

	original := writeAtomicFile
	writeAtomicFile = func(target string, data []byte, options ...atomicfile.Option) error {
		if target == path {
			return errors.New("injected config write failure")
		}
		return original(target, data, options...)
	}
	opts.Executable = "/opt/two"
	_, err = Install(AgentClaude, opts)
	writeAtomicFile = original
	require.ErrorContains(t, err, "injected config write failure")

	// The entry still in the config stays the application's.
	_, err = Uninstall(AgentClaude, path, testMarker)
	require.NoError(t, err)
}

func TestCheckReportsForeignHooksForUninspectedAgents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"hooks":{"AfterAgent":[{"hooks":[{"type":"command","command":"`+foreignCommand+`"}]}]}}`), 0o600))

	result, err := Check(t.Context(), AgentGemini, InstallOptions{ConfigPath: path, Command: "/opt/hook " + testMarker, Marker: testMarker, Hooks: []Hook{{Event: EventStop}}})

	require.NoError(t, err)
	assert.Equal(t, CheckForeign, result.State, result.Reason)
	assert.Equal(t, foreignNextStep, result.NextStep)
}

// A recorded command is not claimed under another matcher, nor where it
// declares another manager.
func TestRecordDoesNotClaimEntriesItDidNotWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		matcher string
		fields  map[string]any
	}{
		"other matcher":      {"Edit", nil},
		"declares a manager": {"Bash", map[string]any{"_managedBy": "skillshare:example"}},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			opts := claudeOptions(path)
			opts.Hooks = []Hook{{Event: EventPreToolUse, Matcher: ToolBash}}
			result, err := Install(AgentClaude, opts)
			require.NoError(t, err)
			root, err := decodeJSONConfig(path, result.Data)
			require.NoError(t, err)
			hooks := root["hooks"].(map[string]any)
			entries := hooks["PreToolUse"].([]any)
			handler := maps.Clone(entries[0].(map[string]any)["hooks"].([]any)[0].(map[string]any))
			maps.Copy(handler, tc.fields)
			hooks["PreToolUse"] = append(entries, map[string]any{"matcher": tc.matcher, "hooks": []any{handler}})
			data, err := marshalJSONConfig(root)
			require.NoError(t, err)
			require.NoError(t, os.WriteFile(path, data, 0o600))

			result, err = Install(AgentClaude, opts)

			require.ErrorIs(t, err, ErrForeignHook)
			require.Len(t, result.Foreign, 1)
			assert.Equal(t, tc.matcher, result.Foreign[0].Matcher)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, data, after)
		})
	}
}

func TestFailedOwnershipWriteNamesTheOwnershipFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	original := writeAtomicFile
	writeAtomicFile = func(target string, data []byte, options ...atomicfile.Option) error {
		if target == ownershipPath(path) {
			return errors.New("injected ownership write failure")
		}
		return original(target, data, options...)
	}
	t.Cleanup(func() { writeAtomicFile = original })

	_, err := Install(AgentClaude, claudeOptions(path))

	require.ErrorContains(t, err, "agent hook ownership "+ownershipPath(path))
}

func TestGroupTagNamesNoManager(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	config := `{"hooks":{"SessionStart":[{"_managedBy":"skillshare:example","hooks":[{"type":"command","command":"` + foreignCommand + `"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	opts := claudeOptions(path)

	result, err := Install(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	require.Len(t, result.Foreign, 1)
	assert.Empty(t, result.Foreign[0].ManagedBy)

	takeOver := opts
	takeOver.ReplaceForeign = true
	_, err = Install(AgentClaude, takeOver)
	require.NoError(t, err)
	result, err = Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.False(t, result.Changed)
}

func TestReplaceRewritesAManagedMovedHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable stub")
	}
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "example"), []byte("#!/bin/sh\n"), 0o700))
	t.Setenv("PATH", bin)
	// The same arguments from an executable PATH finds, tagged by a manager.
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"example agent-hook run `+testMarker+` # skillshare:kata"}`)
	opts := claudeOptions(path)
	takeOver := opts
	takeOver.ReplaceForeign = true
	_, err := Install(AgentClaude, takeOver)
	require.NoError(t, err)

	result, err := Install(AgentClaude, opts)

	require.NoError(t, err)
	assert.False(t, result.Changed)
}

func TestExecFormArgumentsNeverNameAManager(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/opt/other","args":["`+testMarker+`","note # team:entry"]}`)

	result, err := Install(AgentClaude, claudeOptions(path))

	require.ErrorIs(t, err, ErrForeignHook)
	require.Len(t, result.Foreign, 1)
	assert.Empty(t, result.Foreign[0].ManagedBy)
}

func TestCodexOwnershipReadsTheWindowsCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	opts := InstallOptions{ConfigPath: path, Command: "/opt/hook " + testMarker, CommandPowerShell: "& 'C:\\hook.exe' " + testMarker, Marker: testMarker, Hooks: []Hook{{Event: EventStop}}}
	planned, err := PlanInstall(AgentCodex, opts)
	require.NoError(t, err)
	// Another manager owns the Windows command of an otherwise identical hook.
	config := strings.Replace(string(planned.Data), testMarker+`"`, testMarker+` # skillshare:example"`, 2)
	config = strings.Replace(config, testMarker+` # skillshare:example"`, testMarker+`"`, 1)
	require.Contains(t, config, `hook-test # skillshare:example"`)
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))

	result, err := Install(AgentCodex, opts)

	require.ErrorIs(t, err, ErrForeignHook)
	require.Len(t, result.Foreign, 1)
	assert.Equal(t, "skillshare", result.Foreign[0].ManagedBy)
}

func TestDirectEntriesMatchTheMarkerInOneField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agenthook.json")
	const other = `{"type":"command","bash":"echo --source","powershell":"shared-agent-hook-test status"}`
	require.NoError(t, os.WriteFile(path, []byte(`{"version":1,"hooks":{"sessionStart":[`+other+`]}}`), 0o600))

	result, err := Install(AgentCopilot, InstallOptions{ConfigPath: path, Command: "/opt/hook " + testMarker, CommandPowerShell: "& 'C:\\hook.exe' " + testMarker, Marker: testMarker, Hooks: []Hook{{Event: EventStop}}})

	require.NoError(t, err)
	assert.Contains(t, string(result.Data), "echo --source")
}

func TestQuotedHashIsNotAManagerComment(t *testing.T) {
	opts := claudeOptions(filepath.Join(t.TempDir(), "settings.json"))
	opts.Arguments = append(opts.Arguments, "--label", "x # team:alpha")
	_, err := Install(AgentClaude, opts)
	require.NoError(t, err)

	result, err := Install(AgentClaude, opts)

	require.NoError(t, err)
	assert.False(t, result.Changed)
}
