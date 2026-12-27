package agenthook

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/tailscale/hujson"
)

func droidProfile() profileSpec {
	spec := newProfileSpec(
		Profile{
			Agent: AgentDroid, DisplayName: "Factory Droid",
			ConfigFilename: "hooks.json",
			SupportedEvents: []Event{
				EventSessionStart, EventUserPromptSubmit, EventPreToolUse,
				EventPostToolUse, EventNotification, EventStop, EventSessionEnd,
			},
		},
		formatNestedJSON,
		"Execute",
		func() (string, error) { return userDotDir(".factory") },
	)
	// Factory Droid documents Claude-compatible hookSpecificOutput control:
	// https://docs.factory.ai/docs/harness/hooks#pretooluse-control
	spec.responseFormat = responseClaude
	// https://docs.factory.ai/docs/harness/hooks#hook-input
	spec.sessionSourceRequirement = inputRequired
	spec.sessionEndReasonRequirement = inputRequired
	return spec
}

// liftDroidHooks makes root, read from path, hold Droid's events at the top level,
// where Droid reads them in hooks.json:
// https://docs.factory.ai/docs/harness/hooks#configuration
//
// Kit used to write them under "hooks", as in Droid's settings files. Droid ignores
// those, so move them up. Writing hooks.json can turn off hooks the user has
// elsewhere, so copy these in: the older hooks/hooks.json, which Droid reads only
// while hooks.json is absent, and settings.json's entries for each event that
// hooks.json starts to define. It returns settings.json's hooks.
func liftDroidHooks(root map[string]any, path string, exists bool, hooks []nativeHook, uninstall bool) (map[string]any, error) {
	settingsPath := filepath.Join(filepath.Dir(path), "settings.json")
	settings, err := readDroidJSON(settingsPath)
	if err != nil {
		return nil, err
	}
	inSettings, err := jsonHooksObject(settings, settingsPath, false)
	if err != nil {
		return nil, err
	}
	nested, err := jsonHooksObject(root, path, false)
	if err != nil {
		return nil, err
	}
	delete(root, "hooks")
	var older map[string]any
	if len(root) == 0 && (nested != nil || !exists && !uninstall) {
		if older, err = readDroidJSON(filepath.Join(filepath.Dir(path), "hooks", "hooks.json")); err != nil {
			return nil, err
		}
	}
	if nested == nil {
		// Droid was reading the older file, which already replaced settings.json.
		maps.Copy(root, older)
		older = nil
	} else if older["hooksDisabled"] == true {
		older = nil
	}
	added := map[string]bool{}
	for _, source := range []map[string]any{older, nested} {
		for event := range source {
			added[event] = true
		}
	}
	if !uninstall {
		for _, hook := range hooks {
			added[hook.name] = true
		}
	}
	delete(added, "hooksDisabled")
	for event := range added {
		sources := []map[string]any{root, older, nested}
		if _, defined := root[event]; !defined {
			sources[0] = inSettings
		}
		var entries []any
		for _, source := range sources {
			more, err := jsonEventEntries(source, event, path)
			if err != nil {
				return nil, err
			}
			entries = append(entries, more...)
		}
		if len(entries) > 0 {
			root[event] = entries
		}
	}
	return inSettings, nil
}

// readDroidJSON reads a config that kit does not write, so its comments are fine.
func readDroidJSON(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, nil
	}
	if err == nil && len(bytes.TrimSpace(data)) > 0 {
		data, err = hujson.Standardize(data)
	}
	if err != nil {
		return nil, fmt.Errorf("read agent hook config %s: %w", path, err)
	}
	return decodeJSONConfig(path, data)
}
