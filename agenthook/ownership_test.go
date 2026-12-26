package agenthook

import (
	"encoding/base64"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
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

// A moved copy of the hook Check can't inspect is foreign unless adoption is on.
func TestCheckReportsMovedHookForUninspectedAgentsByAdoption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	opts := InstallOptions{ConfigPath: path, Command: "/new/hook " + testMarker, Marker: testMarker, Hooks: []Hook{{Event: EventSessionStart}}}
	moveHook(t, AgentCursor, opts)
	for _, tc := range []struct {
		adopt bool
		want  CheckState
	}{
		{false, CheckForeign},
		{true, CheckUnknown},
	} {
		t.Run(fmt.Sprintf("adopt=%t", tc.adopt), func(t *testing.T) {
			opts.AdoptMatchingArguments = tc.adopt
			result, err := Check(t.Context(), AgentCursor, opts)
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.State, result.Reason)
		})
	}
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

// A group-level _managedBy tag marks its handlers foreign even when a handler's
// command matches the requested registration exactly; takeover moves the
// replaced handler into an untagged group while preserving remaining siblings
// and the original group's tag.
func TestReplaceMovesHandlerOutOfManagedGroupAndPreservesSiblings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	opts := claudeOptions(path)
	seed, err := PlanInstall(AgentClaude, opts)
	require.NoError(t, err)
	seedRoot, err := decodeJSONConfig(path, seed.Data)
	require.NoError(t, err)
	exactHandler := seedRoot["hooks"].(map[string]any)["SessionStart"].([]any)[0].(map[string]any)["hooks"].([]any)[0].(map[string]any)
	seedRoot["hooks"].(map[string]any)["SessionStart"] = []any{
		map[string]any{
			"_managedBy": "skillshare:example",
			"hooks": []any{
				exactHandler,
				map[string]any{"type": "command", "command": "other-tool sibling"},
			},
		},
	}
	config, err := marshalJSONConfig(seedRoot)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, config, 0o600))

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

	// Plan a changed registration so an accidental sidecar write would differ.
	updated := opts
	updated.Executable = "/opt/other-example"
	planned, err := PlanInstall(AgentClaude, updated)
	require.NoError(t, err)
	assert.True(t, planned.Changed)
	after, err := os.ReadFile(sidecar)
	require.NoError(t, err)
	assert.Equal(t, before, after)

	uninstalled, err := PlanUninstall(AgentClaude, opts)
	require.NoError(t, err)
	assert.True(t, uninstalled.Changed)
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

func TestPartialUninstallWithoutInitialSidecarProtectsRemainingForeignHooks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	opts := claudeOptions(path)
	planned, err := PlanInstall(AgentClaude, opts)
	require.NoError(t, err)
	foreign := `"SessionStart": [{"hooks":[{"type":"command","command":"` + foreignCommand + `"}]},`
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(planned.Data), `"SessionStart": [`, foreign, 1)), 0o600))
	require.NoFileExists(t, ownershipPath(path))

	// First uninstall adopts and removes only the exact-match hook, leaving the
	// unlabeled foreign hook and writing an explicit empty record.
	result, err := Uninstall(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	assert.True(t, result.Changed)
	require.FileExists(t, ownershipPath(path))

	// Retrying uninstall with options matching the foreign hook must still refuse
	// without ReplaceForeign.
	retryOpts := InstallOptions{
		ConfigPath: path,
		Command:    foreignCommand,
		Marker:     testMarker,
		Hooks:      []Hook{{Event: EventSessionStart}},
	}
	retry, err := Uninstall(AgentClaude, retryOpts)
	require.ErrorIs(t, err, ErrForeignHook)
	assert.False(t, retry.Changed)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), foreignCommand)
}

func TestUnrecordedMovedExecutableRequiresReplaceForeign(t *testing.T) {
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

	// Without a sidecar record, a differing executable path (such as a
	// PATH-resolved entry written by another hook manager) must not be adopted
	// automatically, even with ReplaceMoved.
	newOpts := claudeOptions(path)
	newOpts.Executable = newExe
	newOpts.ReplaceMoved = true
	_, err = Install(AgentClaude, newOpts)
	require.ErrorIs(t, err, ErrForeignHook)

	// Once recorded, moving the executable still follows the application.
	_, err = Install(AgentClaude, oldOpts)
	require.NoError(t, err)
	res, err := Install(AgentClaude, newOpts)
	require.NoError(t, err)
	assert.True(t, res.Changed)
	assert.Contains(t, string(res.Data), newExe)
}

func TestHermesUninstallPreservesAliasedForeignEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	cmd := "/opt/hook " + testMarker
	opts := InstallOptions{
		ConfigPath: path,
		Command:    cmd,
		Marker:     testMarker,
		Hooks:      []Hook{{Event: EventSessionStart}},
	}
	// Install and record only on_session_start.
	_, err := Install(AgentHermes, opts)
	require.NoError(t, err)

	// Rewrite the YAML so an unrecorded pre_verify event aliases on_session_start's list.
	yamlConfig := "hooks:\n  on_session_start: &shared\n    - command: \"" + cmd + "\"\n  pre_verify: *shared\n"
	require.NoError(t, os.WriteFile(path, []byte(yamlConfig), 0o600))

	result, err := Uninstall(AgentHermes, InstallOptions{ConfigPath: path, Marker: testMarker})
	require.ErrorIs(t, err, ErrForeignHook)
	assert.True(t, result.Changed)
	require.Len(t, result.Foreign, 1)
	assert.Equal(t, "pre_verify", result.Foreign[0].Event)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "on_session_start: &shared []")
	assert.Contains(t, string(data), "pre_verify")
	assert.Contains(t, string(data), cmd)
	_, _, err = readHermesConfig(path)
	require.NoError(t, err)

	// Element-level alias: pre_verify references an anchored hook item inside
	// on_session_start; removing on_session_start must expand the surviving
	// alias so the file still parses cleanly.
	path2 := filepath.Join(t.TempDir(), "config.yaml")
	opts2 := opts
	opts2.ConfigPath = path2
	_, err = Install(AgentHermes, opts2)
	require.NoError(t, err)
	itemAliasYAML := "hooks:\n  on_session_start:\n    - &hook\n      command: \"" + cmd + "\"\n  pre_verify:\n    - *hook\n"
	require.NoError(t, os.WriteFile(path2, []byte(itemAliasYAML), 0o600))

	res2, err := Uninstall(AgentHermes, InstallOptions{ConfigPath: path2, Marker: testMarker})
	require.ErrorIs(t, err, ErrForeignHook)
	assert.True(t, res2.Changed)
	require.Len(t, res2.Foreign, 1)
	assert.Equal(t, "pre_verify", res2.Foreign[0].Event)
	data2, err := os.ReadFile(path2)
	require.NoError(t, err)
	assert.NotContains(t, string(data2), "on_session_start")
	assert.Contains(t, string(data2), "pre_verify")
	assert.Contains(t, string(data2), cmd)
	_, _, err = readHermesConfig(path2)
	require.NoError(t, err)

	// Document-level aliases outside hooks: referencing a removed hook item or
	// mutated hook list from another top-level section must materialize the
	// aliased content so the config reloads without dangling anchors.
	path3 := filepath.Join(t.TempDir(), "config.yaml")
	opts3 := opts
	opts3.ConfigPath = path3
	_, err = Install(AgentHermes, opts3)
	require.NoError(t, err)
	outsideAliasYAML := "" +
		"hooks:\n" +
		"  on_session_start: &shared\n" +
		"    - &hook\n" +
		"      command: \"" + cmd + "\"\n" +
		"backup_list: *shared\n" +
		"backup_item: *hook\n" +
		"merged_item:\n" +
		"  <<: *hook\n" +
		"  extra: keep\n"
	require.NoError(t, os.WriteFile(path3, []byte(outsideAliasYAML), 0o600))

	res3, err := Uninstall(AgentHermes, InstallOptions{ConfigPath: path3, Marker: testMarker})
	require.NoError(t, err)
	assert.True(t, res3.Changed)
	data3, err := os.ReadFile(path3)
	require.NoError(t, err)
	assert.Contains(t, string(data3), "on_session_start: &shared []")
	assert.Contains(t, string(data3), "backup_list:")
	assert.Contains(t, string(data3), "backup_item:")
	assert.Contains(t, string(data3), "extra: keep")
	assert.NotContains(t, string(data3), "*hook")
	assert.NotContains(t, string(data3), "*shared")
	doc3, _, err := readHermesConfig(path3)
	require.NoError(t, err)
	require.NotNil(t, yamlResolvedField(yamlField(doc3.Content[0], "backup_item"), "command"))
	assert.Equal(t, cmd, yamlResolvedField(yamlField(doc3.Content[0], "backup_item"), "command").Value)
	require.NotNil(t, yamlResolvedField(yamlField(doc3.Content[0], "merged_item"), "command"))
	assert.Equal(t, cmd, yamlResolvedField(yamlField(doc3.Content[0], "merged_item"), "command").Value)
	backupList := yamlField(doc3.Content[0], "backup_list")
	require.NotNil(t, backupList)
	require.Len(t, backupList.Content, 1)

	// Enclosing hooks mapping alias: backup_hooks aliasing hooks must preserve
	// the pre-uninstall hooks mapping instead of emptying along with hooks.
	path4 := filepath.Join(t.TempDir(), "config.yaml")
	opts4 := opts
	opts4.ConfigPath = path4
	_, err = Install(AgentHermes, opts4)
	require.NoError(t, err)
	mappingAliasYAML := "" +
		"hooks: &all_hooks\n" +
		"  on_session_start:\n" +
		"    - command: \"" + cmd + "\"\n" +
		"backup_hooks: *all_hooks\n"
	require.NoError(t, os.WriteFile(path4, []byte(mappingAliasYAML), 0o600))

	res4, err := Uninstall(AgentHermes, InstallOptions{ConfigPath: path4, Marker: testMarker})
	require.NoError(t, err)
	assert.True(t, res4.Changed)
	doc4, _, err := readHermesConfig(path4)
	require.NoError(t, err)
	assert.Nil(t, yamlField(yamlField(doc4.Content[0], "hooks"), "on_session_start"))
	backupHooks := yamlField(doc4.Content[0], "backup_hooks")
	require.NotNil(t, backupHooks)
	backupStart := yamlField(backupHooks, "on_session_start")
	require.NotNil(t, backupStart)
	require.Len(t, backupStart.Content, 1)
	assert.Equal(t, cmd, yamlResolvedField(backupStart.Content[0], "command").Value)

	// Install append to an anchored event list aliased by another event must
	// materialize the alias first so the hook is not registered on the other event.
	path5 := filepath.Join(t.TempDir(), "config.yaml")
	appendAliasYAML := "" +
		"hooks:\n" +
		"  on_session_start: &shared\n" +
		"    - command: \"/usr/bin/other\"\n" +
		"  pre_verify: *shared\n"
	require.NoError(t, os.WriteFile(path5, []byte(appendAliasYAML), 0o600))
	opts5 := opts
	opts5.ConfigPath = path5
	res5, err := Install(AgentHermes, opts5)
	require.NoError(t, err)
	assert.True(t, res5.Changed)
	doc5, _, err := readHermesConfig(path5)
	require.NoError(t, err)
	hooks5 := yamlField(doc5.Content[0], "hooks")
	require.Len(t, yamlField(hooks5, "on_session_start").Content, 2)
	require.Len(t, yamlField(hooks5, "pre_verify").Content, 1)
	assert.Equal(t, "/usr/bin/other", yamlResolvedField(yamlField(hooks5, "pre_verify").Content[0], "command").Value)
	res5Again, err := Install(AgentHermes, opts5)
	require.NoError(t, err)
	assert.False(t, res5Again.Changed)
}

func TestHermesDecodedScalarOwnership(t *testing.T) {
	command := "/opt/hook " + testMarker
	for name, tc := range map[string]struct {
		command string
		manager string
		want    string
	}{
		"custom tag": {"!tool " + strconv.Quote(command), "!tool owner:hook", "owner"},
		"binary":     {"!!binary " + base64.StdEncoding.EncodeToString([]byte(command)), "!!binary b3duZXI6aG9vaw==", "owner"},
		"number":     {strconv.Quote(command), "42", "42"},
		"boolean":    {strconv.Quote(command), "true", "true"},
		"null":       {strconv.Quote(command), "~", "null"},
	} {
		for _, install := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/install=%t", name, install), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yaml")
				opts := InstallOptions{ConfigPath: path, Command: command, Marker: testMarker, Hooks: []Hook{{Event: EventSessionStart}}}
				_, err := Install(AgentHermes, opts)
				require.NoError(t, err)
				config := "hooks:\n  on_session_start:\n    - command: " + tc.command + "\n      _managedBy: " + tc.manager + "\n"
				require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
				var result Result
				if install {
					result, err = Install(AgentHermes, opts)
				} else {
					result, err = Uninstall(AgentHermes, opts)
				}
				require.ErrorIs(t, err, ErrForeignHook)
				require.Len(t, result.Foreign, 1)
				assert.Equal(t, tc.want, result.Foreign[0].ManagedBy)
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, config, string(data))
			})
		}
	}
}

func TestReplaceForeignRewritesUntaggedMovedExecutable(t *testing.T) {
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

	// Plain install refuses the unrecorded differing executable even with ReplaceMoved=false.
	newOpts := claudeOptions(path)
	newOpts.Executable = newExe
	_, err = Install(AgentClaude, newOpts)
	require.ErrorIs(t, err, ErrForeignHook)

	// --replace must replace the foreign executable with the requested one rather
	// than preserving and recording the foreign executable via sameMovedHook.
	replaceOpts := newOpts
	replaceOpts.ReplaceForeign = true
	res, err := Install(AgentClaude, replaceOpts)
	require.NoError(t, err)
	assert.True(t, res.Changed)
	assert.Contains(t, string(res.Data), newExe)
	assert.NotContains(t, string(res.Data), oldExe)

	// A follow-up plain install sees the new executable as owned and unchanged.
	again, err := Install(AgentClaude, newOpts)
	require.NoError(t, err)
	assert.False(t, again.Changed)
}

func TestBareManagedByWithoutColonProtectsHook(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	cmd := "/opt/example agent-hook run " + testMarker
	opts := InstallOptions{
		ConfigPath: path,
		Command:    cmd,
		Marker:     testMarker,
		Hooks:      []Hook{{Event: EventSessionStart}},
	}
	// Both handler-level and group-level bare "_managedBy" values without a
	// colon must block silent adoption and report the manager name.
	handlerTagged := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":` + strconv.Quote(cmd) + `,"_managedBy":"dotfiles"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(handlerTagged), 0o600))

	res, err := Install(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	require.Len(t, res.Foreign, 1)
	assert.Equal(t, "dotfiles", res.Foreign[0].ManagedBy)

	res, err = Uninstall(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	require.Len(t, res.Foreign, 1)
	assert.Equal(t, "dotfiles", res.Foreign[0].ManagedBy)

	groupTagged := `{"hooks":{"SessionStart":[{"_managedBy":"dotfiles","hooks":[{"type":"command","command":` + strconv.Quote(cmd) + `}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(groupTagged), 0o600))

	res, err = Install(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	require.Len(t, res.Foreign, 1)
	assert.Equal(t, "dotfiles", res.Foreign[0].ManagedBy)
}

func TestLiteralPreSidecarClaudeFixtureAdoption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	// Literal pre-sidecar config matching the format released callers wrote
	// before ownership sidecars existed (not generated by PlanInstall).
	fixture := `{
  "hooks": {
    "SessionStart": [
      {
        "hooks": [
          {
            "command": "/opt/example agent-hook run --source shared-agent-hook-test",
            "type": "command"
          }
        ]
      }
    ]
  }
}
`
	require.NoError(t, os.WriteFile(path, []byte(fixture), 0o600))
	opts := InstallOptions{
		ConfigPath: path,
		Command:    "/opt/example agent-hook run --source shared-agent-hook-test",
		Marker:     testMarker,
		Hooks:      []Hook{{Event: EventSessionStart}},
	}
	res, err := Install(AgentClaude, opts)
	require.NoError(t, err)
	assert.False(t, res.Changed)
	_, err = os.Stat(ownershipPath(path))
	require.NoError(t, err)
}

func TestForeignHookNamesWindowsCommandWithQuotedMarker(t *testing.T) {
	windows := `& 'C:\other.exe' --source 'shared-agent-hook-test' --different`
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/opt/other","commandWindows":`+strconv.Quote(windows)+`}`)
	opts := claudeOptions(path)
	opts.AdoptMatchingArguments = true
	result, err := Install(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	assert.Equal(t, []ForeignHook{{Event: "SessionStart", Command: "/opt/other", CommandWindows: windows}}, result.Foreign)
}

func TestForeignHookNamesWindowsCommandHoldingMarker(t *testing.T) {
	windows := "& 'other.exe' " + testMarker
	path := filepath.Join(t.TempDir(), "settings.json")
	config := `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"/opt/other","commandWindows":"` + windows + `"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))
	opts := claudeOptions(path)
	opts.Hooks = []Hook{{Event: EventPreToolUse, Matcher: ToolBash}}

	result, err := Install(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	foreign := ForeignHook{Event: "PreToolUse", Matcher: "Bash", Command: "/opt/other", CommandWindows: windows}
	assert.Equal(t, []ForeignHook{foreign}, result.Foreign)
	assert.Equal(t, `PreToolUse "/opt/other" (Windows `+strconv.Quote(windows)+`) (matcher "Bash")`, foreign.String())

	check, err := Check(t.Context(), AgentClaude, opts)
	require.NoError(t, err)
	assert.Equal(t, CheckForeign, check.State)
	assert.Contains(t, check.Reason, strconv.Quote(windows))
	assert.Contains(t, check.Reason, `(matcher "Bash")`)
}

func TestCodexHookStatusMessage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	opts := claudeOptions(path)
	first, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	opts.Hooks[0].StatusMessage = "Session start"
	unchanged, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	require.False(t, unchanged.Changed)
	custom := strings.Replace(string(first.Data), `"type": "command"`, `"type": "command", "statusMessage": "My label"`, 1)
	require.Contains(t, custom, "My label")
	require.NoError(t, os.WriteFile(path, []byte(custom), 0o600))
	result, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	assert.False(t, result.Changed)
	assert.Contains(t, string(result.Data), "My label")

	opts.Arguments = append(opts.Arguments, "--verbose")
	updated, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	assert.Contains(t, string(updated.Data), `"statusMessage": "My label"`)
	assert.Contains(t, string(updated.Data), "--verbose")

	opts.Hooks[0].Matcher = "startup"
	rematched, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	assert.Contains(t, string(rematched.Data), `"statusMessage": "My label"`)
	assert.Contains(t, string(rematched.Data), `"matcher": "startup"`)

	opts.ConfigPath = filepath.Join(t.TempDir(), "hooks.json")
	fresh, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	assert.Contains(t, string(fresh.Data), `"statusMessage": "Session start"`)

	opts.Hooks[0].StatusMessage = ""
	opts.ConfigPath = filepath.Join(t.TempDir(), "hooks.json")
	_, err = Install(AgentCodex, opts)
	require.NoError(t, err)
	opts.Hooks[0].StatusMessage = "Session start"
	opts.Arguments = append(opts.Arguments, "--debug")
	rewritten, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	assert.Contains(t, string(rewritten.Data), `"statusMessage": "Session start"`)
}

func TestCodexHookStatusMessageSharedMatcher(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	opts := claudeOptions(path)
	opts.Hooks[0].StatusMessage = "My label"
	first, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	shared := strings.Replace(string(first.Data), `"hooks": [`, `"hooks": [{"type":"command","command":"other"},`, 1)
	require.NoError(t, os.WriteFile(path, []byte(shared), 0o600))

	opts.Hooks[0].Matcher = "startup"
	opts.Hooks[0].StatusMessage = "New default"
	result, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	root, err := decodeJSONConfig(path, result.Data)
	require.NoError(t, err)
	groups := root["hooks"].(map[string]any)["SessionStart"].([]any)
	require.Len(t, groups, 2)
	assert.Equal(t, map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "other"}}}, groups[0])
	moved := groups[1].(map[string]any)
	assert.Equal(t, "startup", moved["matcher"])
	assert.Equal(t, "My label", moved["hooks"].([]any)[0].(map[string]any)["statusMessage"])
}

func TestCodexHookStatusMessagePlaceholder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	opts := claudeOptions(path)
	opts.Hooks[0].StatusMessage = "Default"
	opts.ReplaceForeign = true
	config := `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"placeholder --source shared-agent-hook-test","statusMessage":"My label"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(config), 0o600))

	result, err := Install(AgentCodex, opts)
	require.NoError(t, err)
	require.NotContains(t, string(result.Data), "placeholder")
	assert.Contains(t, string(result.Data), `"statusMessage": "My label"`)
}

func TestForeignHookStringHidesControlCharacters(t *testing.T) {
	hook := ForeignHook{Event: "Stop\x1b]52;c;eA==\a", Command: "run", ManagedBy: "x\x1b[2J"}
	assert.NotContains(t, hook.String(), "\x1b")
	assert.Equal(t, `Stop "run" (managed by skillshare)`, ForeignHook{Event: "Stop", Command: "run", ManagedBy: "skillshare"}.String())
}
