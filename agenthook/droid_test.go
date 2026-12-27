package agenthook

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDroidKeepsEveryHookItRuns(t *testing.T) {
	entry := func(command string) string {
		return `[{"hooks":[{"type":"command","command":"` + command + `"}]}]`
	}
	const ours = "/opt/hook " + testMarker
	settings := `{
  // Droid accepts comments here.
  "hooks": {"PreToolUse": ` + entry("settings-guard") + `, "Stop": ` + entry("settings-stop") + `}
}`
	for _, tc := range []struct {
		name      string
		files     map[string]string
		uninstall bool
		want      map[string][]string
	}{
		{
			"new file",
			map[string]string{"settings.json": settings},
			false,
			map[string][]string{"PreToolUse": {"settings-guard", ours}},
		},
		{
			"older file",
			map[string]string{"hooks/hooks.json": `{"PreToolUse":` + entry("older-guard") + `}`, "settings.json": settings},
			false,
			map[string][]string{"PreToolUse": {"older-guard", ours}},
		},
		{"file from an earlier kit", map[string]string{
			"hooks.json":       `{"hooks":{"PreToolUse":` + entry(ours) + `,"Stop":` + entry("other-app") + `}}`,
			"hooks/hooks.json": `{"PreToolUse":` + entry("older-guard") + `}`,
			"settings.json":    settings,
		}, false, map[string][]string{"PreToolUse": {"settings-guard", "older-guard", ours}, "Stop": {"settings-stop", "other-app"}}},
		{
			"uninstall from a file from an earlier kit",
			map[string]string{"hooks.json": `{"hooks":{"PreToolUse":` + entry(ours) + `,"Stop":` + entry("other-app") + `}}`},
			true,
			map[string][]string{"Stop": {"other-app"}},
		},
		{
			"event already defined",
			map[string]string{"hooks.json": `{"hooksDisabled":false,"PreToolUse":` + entry("mine") + `}`, "settings.json": settings},
			false,
			map[string][]string{"PreToolUse": {"mine", ours}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			require.NoError(t, os.Mkdir(filepath.Join(dir, "hooks"), 0o700))
			for name, content := range tc.files {
				require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
			}
			opts := InstallOptions{ConfigPath: filepath.Join(dir, "hooks.json"), Command: ours, Marker: testMarker, Hooks: []Hook{{Event: EventPreToolUse}}}
			run := Install
			if tc.uninstall {
				run = Uninstall
			}
			_, err := run(AgentDroid, opts)
			require.NoError(t, err)

			data, err := os.ReadFile(opts.ConfigPath)
			require.NoError(t, err)
			var root map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(data, &root))
			assert.Equal(t, tc.name == "event already defined", root["hooksDisabled"] != nil)
			delete(root, "hooksDisabled")
			got := map[string][]string{}
			for event, raw := range root {
				var groups []struct{ Hooks []struct{ Command string } }
				require.NoError(t, json.Unmarshal(raw, &groups), event)
				got[event] = nil
				for _, group := range groups {
					for _, handler := range group.Hooks {
						got[event] = append(got[event], handler.Command)
					}
				}
			}
			assert.Equal(t, tc.want, got)

			again, err := run(AgentDroid, opts)
			require.NoError(t, err)
			assert.False(t, again.Changed)
		})
	}
}

func TestDroidSettingsFileHoldsEventsUnderHooks(t *testing.T) {
	result, err := PlanInstall(AgentDroid, InstallOptions{
		ConfigPath: filepath.Join(t.TempDir(), "settings.json"), Command: "/opt/hook " + testMarker, Marker: testMarker, Hooks: []Hook{{Event: EventStop}},
	})
	require.NoError(t, err)
	var root struct{ Hooks map[string]any }
	require.NoError(t, json.Unmarshal(result.Data, &root))
	assert.Contains(t, root.Hooks, "Stop")
}
