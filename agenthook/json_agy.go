package agenthook

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
)

type agyHookPlan struct {
	data           []byte
	changed        bool
	count          int
	disabled       bool
	invalidEnabled bool
}

// planAgyJSONConfig writes agy's hooks file, whose top-level keys name hook
// groups. Tool events hold matcher groups and the other events hold handlers
// directly: https://antigravity.google/docs/hooks/
// Install keeps its hooks in one group named by the marker itself, so each
// application keeps its own enabled setting; uninstall removes the commands
// owner claims from every group.
func planAgyJSONConfig(path string, owner *ownership, command string, hooks []nativeHook, uninstall bool) (agyHookPlan, error) {
	root, exists, err := readJSONConfig(path)
	if err != nil {
		return agyHookPlan{}, err
	}
	before, err := marshalJSONConfig(root)
	if err != nil {
		return agyHookPlan{}, fmt.Errorf("encode existing agent hook config %s: %w", path, err)
	}
	marker := owner.marker
	entries := make([]any, len(hooks))
	for i, hook := range hooks {
		handler := map[string]any{"type": "command", "command": command}
		if hook.timeout > 0 {
			handler["timeout"] = hook.timeout
		}
		entries[i] = handler
		matcher := ""
		if agyToolEvent(hook.name) {
			matcher = hook.matcher
			if matcher == "" {
				matcher = "*"
			}
			entries[i] = map[string]any{"matcher": matcher, "hooks": []any{handler}}
		} else if hook.matcher != "" {
			return agyHookPlan{}, errors.New("agy only supports matchers on PreToolUse and PostToolUse hooks")
		}
		owner.want(hook.name, agyScope(marker, matcher), agyText(handler))
	}
	var plan agyHookPlan
	for name, raw := range root {
		group, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		removed, err := removeOwnedAgyHooks(group, owner, path, name)
		if err != nil {
			return agyHookPlan{}, err
		}
		if removed == 0 {
			continue
		}
		plan.count += removed
		if raw, exists := group["enabled"]; exists {
			enabled, valid := raw.(bool)
			plan.invalidEnabled = plan.invalidEnabled || !valid
			plan.disabled = plan.disabled || (valid && !enabled)
		}
		// Install refills its own group, which keeps the user's enabled
		// setting.
		if agyGroupEmpty(group) && (uninstall || name != marker) {
			delete(root, name)
		}
	}
	if !uninstall {
		name := marker
		group := map[string]any{}
		if raw, exists := root[name]; exists {
			var ok bool
			if group, ok = raw.(map[string]any); !ok {
				return agyHookPlan{}, fmt.Errorf("agent hook config %s hook %q must be an object", path, name)
			}
		}
		root[name] = group
		for i, hook := range hooks {
			existing, _ := group[hook.name].([]any)
			group[hook.name] = append(existing, entries[i])
		}
	}
	after, err := marshalJSONConfig(root)
	if err != nil {
		return agyHookPlan{}, fmt.Errorf("encode agent hook config %s: %w", path, err)
	}
	plan.data = after
	plan.changed = (!uninstall || exists) && !bytes.Equal(before, after)
	return plan, nil
}

func agyToolEvent(name string) bool {
	return name == "PreToolUse" || name == "PostToolUse"
}

// removeOwnedAgyHooks drops the commands owner claims from one group, both
// direct handlers and handlers inside matcher groups, and counts the commands
// removed.
func removeOwnedAgyHooks(group map[string]any, owner *ownership, path, name string) (int, error) {
	removed := 0
	for event, raw := range group {
		if event == "enabled" {
			continue
		}
		entries, ok := raw.([]any)
		if !ok {
			return 0, fmt.Errorf("agent hook config %s hook %q event %q must be an array", path, name, event)
		}
		before := removed
		kept := make([]any, 0, len(entries))
		for _, rawEntry := range entries {
			entry, _ := rawEntry.(map[string]any)
			handlers, nested := entry["hooks"].([]any)
			if !nested {
				if owner.ownsIn(event, "", agyScope(name, ""), agyText(rawEntry), entry, nil) {
					removed++
					continue
				}
				kept = append(kept, rawEntry)
				continue
			}
			keptHandlers := make([]any, 0, len(handlers))
			matcher, _ := entry["matcher"].(string)
			for _, handler := range handlers {
				fields, _ := handler.(map[string]any)
				if owner.ownsIn(event, matcher, agyScope(name, matcher), agyText(handler), fields, entry) {
					removed++
					continue
				}
				keptHandlers = append(keptHandlers, handler)
			}
			if len(keptHandlers) == 0 && len(handlers) > 0 {
				continue
			}
			if len(keptHandlers) != len(handlers) {
				entry["hooks"] = keptHandlers
			}
			kept = append(kept, entry)
		}
		if removed == before {
			continue
		}
		if len(kept) == 0 {
			delete(group, event)
		} else {
			group[event] = kept
		}
	}
	return removed, nil
}

func agyGroupEmpty(group map[string]any) bool {
	for key := range group {
		if key != "enabled" {
			return false
		}
	}
	return true
}

func agyScope(groupName, matcher string) string {
	return groupName + "\x00" + matcher
}

// agyText reads an Antigravity handler. On Windows, Antigravity executes hooks
// through cmd.exe where "#" is not a comment delimiter, so shell comment
// parsing is skipped there.
func agyText(raw any) hookText {
	text := nestedText(raw)
	handler, _ := raw.(map[string]any)
	command, _ := handler["command"].(string)
	text.variants = []func() ([]string, error){func() ([]string, error) { return agyHookWords(command) }}
	if runtime.GOOS == "windows" {
		text.shell = nil
	}
	text.fold = []bool{runtime.GOOS == "windows"}
	return text
}
