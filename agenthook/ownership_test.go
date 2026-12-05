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
	for name, tc := range map[string]struct{ group, manager string }{
		"command comment": {`{"hooks":[{"type":"command","command":"` + foreignCommand + ` # skillshare:kata"}]}`, "skillshare"},
		"managed key":     {`{"hooks":[{"type":"command","command":"` + foreignCommand + `","_managedBy":"skillshare:kata"}]}`, "skillshare"},
		"group key":       {`{"_managedBy":"skillshare:kata","hooks":[{"type":"command","command":"` + foreignCommand + `"}]}`, "skillshare"},
		"exec arguments":  {`{"hooks":[{"type":"command","command":"/opt/other","args":["` + testMarker + `","note # team:entry"]}]}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			require.NoError(t, os.WriteFile(path, []byte(`{"hooks":{"SessionStart":[`+tc.group+`]}}`), 0o600))
			result, err := PlanInstall(AgentClaude, claudeOptions(path))
			require.ErrorIs(t, err, ErrForeignHook)
			require.Len(t, result.Foreign, 1)
			assert.Equal(t, tc.manager, result.Foreign[0].ManagedBy)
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

	result, err := Uninstall(AgentClaude, InstallOptions{ConfigPath: path, Marker: testMarker})

	require.ErrorIs(t, err, ErrForeignHook)
	assert.True(t, result.Changed)
	assert.Equal(t, []ForeignHook{{Event: "SessionStart", Command: foreignCommand}}, result.Foreign)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), foreignCommand)
	assert.NotContains(t, string(data), "/opt/example")
	// An explicit empty record stays while foreign hooks remain so retrying
	// uninstall with a matching registration cannot adopt and delete them.
	require.FileExists(t, ownershipPath(path))

	retryOpts := InstallOptions{
		ConfigPath: path,
		Command:    foreignCommand,
		Marker:     testMarker,
		Hooks:      []Hook{{Event: EventSessionStart}},
	}
	retry, err := Uninstall(AgentClaude, retryOpts)
	require.ErrorIs(t, err, ErrForeignHook)
	assert.False(t, retry.Changed)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), foreignCommand)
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

	result, err = Uninstall(AgentClaude, InstallOptions{ConfigPath: opts.ConfigPath, Marker: testMarker})
	require.NoError(t, err)
	assert.True(t, result.Changed)
	assert.NotContains(t, string(result.Data), testMarker)
	assert.NoFileExists(t, ownershipPath(opts.ConfigPath))
}

func TestUninstallWithCommandAdoptsIdenticalUnrecordedHooks(t *testing.T) {
	opts := writeUnrecordedClaudeConfig(t, func(s string) string { return s })

	_, err := Uninstall(AgentClaude, InstallOptions{ConfigPath: opts.ConfigPath, Marker: testMarker})
	require.ErrorIs(t, err, ErrForeignHook)
	result, err := Uninstall(AgentClaude, opts)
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

			result, err = Uninstall(tc.agent, InstallOptions{ConfigPath: path, Marker: testMarker})
			require.ErrorIs(t, err, ErrForeignHook)
			assert.False(t, result.Changed)
			assert.Len(t, result.Foreign, 1)

			takeOver := opts
			takeOver.ReplaceForeign = true
			result, err = Install(tc.agent, takeOver)
			require.NoError(t, err)
			assert.NotContains(t, string(result.Data), foreignCommand)
			result, err = Uninstall(tc.agent, InstallOptions{ConfigPath: path, Marker: testMarker})
			require.NoError(t, err)
			assert.NotContains(t, string(result.Data), testMarker)
		})
	}
}

func TestFailedConfigWriteKeepsTheOldRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	opts := claudeOptions(path)
	opts.Executable = "/opt/one"
	_, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	beforeConfig, err := os.ReadFile(path)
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

	// Pre-publication failure must roll the sidecar back so the unwritten
	// /opt/two entry is not recorded as owned.
	optsTwo := claudeOptions(path)
	optsTwo.Executable = "/opt/two"
	plannedTwo, err := PlanInstall(AgentClaude, optsTwo)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, plannedTwo.Data, 0o600))
	_, err = PlanUninstall(AgentClaude, InstallOptions{ConfigPath: path, Marker: testMarker})
	require.ErrorIs(t, err, ErrForeignHook)

	// Restore /opt/one config and confirm the originally installed entry is
	// still owned and removable.
	require.NoError(t, os.WriteFile(path, beforeConfig, 0o600))
	_, err = Uninstall(AgentClaude, InstallOptions{ConfigPath: path, Marker: testMarker})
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

// A copy of the application's command is not claimed under another matcher,
// nor, recorded or not, where it declares another manager.
func TestInstallDoesNotClaimEntriesItDidNotWrite(t *testing.T) {
	for name, tc := range map[string]struct {
		recorded bool
		matcher  string
		fields   map[string]any
	}{
		"other matcher":                 {true, "Edit", nil},
		"declares a manager":            {true, "Bash", map[string]any{"_managedBy": "skillshare:example"}},
		"declares a manager, no record": {false, "Bash", map[string]any{"_managedBy": "skillshare:example"}},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			opts := claudeOptions(path)
			opts.Hooks = []Hook{{Event: EventPreToolUse, Matcher: ToolBash}}
			install := Install
			if !tc.recorded {
				install = PlanInstall
			}
			result, err := install(AgentClaude, opts)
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

// A group-level _managedBy tag marks its handlers foreign; takeover moves the
// replaced handler into an untagged group while preserving remaining siblings
// and the original group's tag.
func TestReplaceMovesHandlerOutOfManagedGroupAndPreservesSiblings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	config := `{"hooks":{"SessionStart":[{"_managedBy":"skillshare:example","hooks":[{"type":"command","command":"` + foreignCommand + `"},{"type":"command","command":"other-tool sibling"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	opts := claudeOptions(path)

	// Without --replace, an identical command inside a foreign-tagged group is still foreign.
	planned, err := PlanInstall(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	require.Len(t, planned.Foreign, 1)
	assert.Equal(t, "skillshare", planned.Foreign[0].ManagedBy)

	takeOver := opts
	takeOver.ReplaceForeign = true
	res, err := Install(AgentClaude, takeOver)
	require.NoError(t, err)
	assert.True(t, res.Changed)

	// Remaining sibling stays inside the original _managedBy group; kit's new
	// handler lives in a separate untagged group, so a normal reinstall succeeds.
	root, err := decodeJSONConfig(path, res.Data)
	require.NoError(t, err)
	entries := root["hooks"].(map[string]any)["SessionStart"].([]any)
	require.Len(t, entries, 2)
	foreignGroup := entries[0].(map[string]any)
	assert.Equal(t, "skillshare:example", foreignGroup["_managedBy"])
	require.Len(t, foreignGroup["hooks"].([]any), 1)
	assert.Equal(t, "other-tool sibling", foreignGroup["hooks"].([]any)[0].(map[string]any)["command"])

	ownedGroup := entries[1].(map[string]any)
	assert.Nil(t, ownedGroup["_managedBy"])
	require.Len(t, ownedGroup["hooks"].([]any), 1)

	result, err := Install(AgentClaude, opts)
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
	takeOver := claudeOptions(path)
	takeOver.ReplaceForeign = true

	result, err := Install(AgentClaude, takeOver)

	require.NoError(t, err)
	assert.NotContains(t, string(result.Data), "skillshare")
}

func TestCodexOwnershipReadsTheWindowsCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	opts := InstallOptions{ConfigPath: path, Command: "/opt/hook " + testMarker, CommandPowerShell: "& 'C:\\hook.exe' " + testMarker, Marker: testMarker, Hooks: []Hook{{Event: EventStop}}}
	planned, err := PlanInstall(AgentCodex, opts)
	require.NoError(t, err)
	// Another manager owns the Windows command of an otherwise identical hook.
	root, err := decodeJSONConfig(path, planned.Data)
	require.NoError(t, err)
	handler := root["hooks"].(map[string]any)["Stop"].([]any)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	handler["commandWindows"] = handler["commandWindows"].(string) + " # skillshare:example"
	config, err := marshalJSONConfig(root)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, config, 0o600))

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

func TestPlanOperationsLeaveSidecarUnchanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	opts := claudeOptions(path)
	_, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	sidecar := ownershipPath(path)
	before, err := os.ReadFile(sidecar)
	require.NoError(t, err)

	_, err = PlanInstall(AgentClaude, opts)
	require.NoError(t, err)
	after, err := os.ReadFile(sidecar)
	require.NoError(t, err)
	assert.Equal(t, before, after)

	_, err = PlanUninstall(AgentClaude, opts)
	require.NoError(t, err)
	after, err = os.ReadFile(sidecar)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}

func TestCorruptOrUnsupportedSidecarFailsEvenWithReplace(t *testing.T) {
	for name, body := range map[string]string{
		"corrupt json":        "{not json",
		"unsupported version": `{"version":99,"owned":{}}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.json")
			require.NoError(t, os.WriteFile(ownershipPath(path), []byte(body), 0o600))
			opts := claudeOptions(path)
			opts.ReplaceForeign = true

			_, err := Install(AgentClaude, opts)
			require.Error(t, err)
			assert.Contains(t, err.Error(), ownershipPath(path))
		})
	}
}

func TestFingerprintsPreserveArgvAndFieldBoundaries(t *testing.T) {
	// Exec-form argv boundaries: ["a b","c"] vs ["a","b c"] must not collide.
	h1 := map[string]any{"type": "command", "command": "/opt/ex", "args": []any{"a b", "c", testMarker}}
	h2 := map[string]any{"type": "command", "command": "/opt/ex", "args": []any{"a", "b c", testMarker}}
	assert.NotEqual(t, nestedText(h1).print(), nestedText(h2).print())

	// Nested commandWindows-only marker is still detected.
	winOnly := map[string]any{"type": "command", "command": "/opt/other", "commandWindows": "& 'C:\\ex.exe' " + testMarker}
	assert.True(t, nestedText(winOnly).contains(testMarker))

	// Direct JSON field names distinguish bash from powershell.
	d1 := map[string]any{"bash": "echo " + testMarker}
	d2 := map[string]any{"powershell": "echo " + testMarker}
	assert.NotEqual(t, directText(d1).print(), directText(d2).print())

	// Antigravity entries in another group name do not adopt as the app's own.
	path := filepath.Join(t.TempDir(), "hooks.json")
	opts := InstallOptions{ConfigPath: path, Command: "/opt/hook " + testMarker, Marker: testMarker, Hooks: []Hook{{Event: EventStop}}}
	require.NoError(t, os.WriteFile(path, []byte(`{"foreign-group":{"Stop":[{"type":"command","command":"/opt/hook `+testMarker+`"}]}}`), 0o600))
	result, err := PlanInstall(AgentAgy, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	require.Len(t, result.Foreign, 1)
}

func TestCheckIgnoresReplaceForeign(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"hooks":{"AfterAgent":[{"hooks":[{"type":"command","command":"`+foreignCommand+`"}]}]}}`), 0o600))
	opts := InstallOptions{
		ConfigPath:     path,
		Command:        "/opt/hook " + testMarker,
		Marker:         testMarker,
		Hooks:          []Hook{{Event: EventStop}},
		ReplaceForeign: true,
	}

	result, err := Check(t.Context(), AgentGemini, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckForeign, result.State, result.Reason)
}

func TestInstallAdoptsUnrecordedMovedExecutableWithoutSidecar(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX executable stub")
	}
	oldBin, newBin := t.TempDir(), t.TempDir()
	oldExe := filepath.Join(oldBin, "example")
	newExe := filepath.Join(newBin, "example")
	require.NoError(t, os.WriteFile(oldExe, []byte("#!/bin/sh\n"), 0o700))
	require.NoError(t, os.WriteFile(newExe, []byte("#!/bin/sh\n"), 0o700))

	path := filepath.Join(t.TempDir(), "settings.json")
	oldOpts := claudeOptions(path)
	oldOpts.Executable = oldExe
	planned, err := PlanInstall(AgentClaude, oldOpts)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, planned.Data, 0o600))

	// Upgrading from pre-sidecar config after the executable moved must adopt
	// the existing untagged hook instead of failing with ErrForeignHook.
	newOpts := claudeOptions(path)
	newOpts.Executable = newExe
	result, err := Install(AgentClaude, newOpts)
	require.NoError(t, err)
	assert.False(t, result.Changed)
	require.FileExists(t, ownershipPath(path))

	// With ReplaceMoved: true on a pre-sidecar config, the moved hook is still
	// adopted and rewritten to the new executable without requiring ReplaceForeign.
	path2 := filepath.Join(t.TempDir(), "settings.json")
	oldOpts2 := claudeOptions(path2)
	oldOpts2.Executable = oldExe
	planned2, err := PlanInstall(AgentClaude, oldOpts2)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path2, planned2.Data, 0o600))

	replaceOpts := claudeOptions(path2)
	replaceOpts.Executable = newExe
	replaceOpts.ReplaceMoved = true
	res2, err := Install(AgentClaude, replaceOpts)
	require.NoError(t, err)
	assert.True(t, res2.Changed)
	assert.Contains(t, string(res2.Data), newExe)
	assert.NotContains(t, string(res2.Data), oldExe)
}
