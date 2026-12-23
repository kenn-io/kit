package agenthook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"runtime"
	"slices"
	"strings"
)

func planDirectJSONConfig(
	spec profileSpec,
	path string,
	owner *ownership,
	command, commandWindows string,
	hooks []nativeHook,
	uninstall bool,
) ([]byte, bool, error) {
	root, exists, err := readJSONConfig(path)
	if err != nil {
		return nil, false, err
	}
	if spec.requireVersion {
		if version, ok := root["version"]; ok {
			if !directJSONVersionOne(version) {
				return nil, false, fmt.Errorf(
					"agent hook config %s version must be 1", path,
				)
			}
		}
	}
	before, err := marshalJSONConfig(root)
	if err != nil {
		return nil, false, fmt.Errorf("encode existing agent hook config %s: %w", path, err)
	}

	entries := make([]map[string]any, len(hooks))
	for i, hook := range hooks {
		entry := map[string]any{"type": "command"}
		if slices.Contains(spec.failClosedEvents, hook.event) {
			entry["failClosed"] = true
		}
		if hook.matcher != "" {
			entry["matcher"] = hook.matcher
		}
		if hook.timeout > 0 {
			entry[spec.timeoutField] = hook.timeout
		}
		if spec.windowsCommandStyle == windowsCommandPowerShell && commandWindows != "" {
			entry["bash"] = command
			entry["powershell"] = commandWindows
		} else {
			entry["command"] = command
		}
		owner.want(hook.name, hook.matcher, directText(entry))
		entries[i] = entry
	}
	hooksObject, err := jsonHooksObject(root, path, !uninstall)
	if err != nil {
		return nil, false, err
	}
	var positions map[string]int
	if hooksObject != nil {
		positions, err = removeOwnedDirectJSONHooks(hooksObject, owner, path)
		if err != nil {
			return nil, false, err
		}
	}
	if !uninstall {
		if hooksObject == nil {
			return nil, false, fmt.Errorf("agent hook config %s has no hooks object", path)
		}
		if spec.requireVersion {
			if _, exists := root["version"]; !exists {
				root["version"] = 1
			}
		}
		for i, hook := range hooks {
			existing, err := jsonEventEntries(hooksObject, hook.name, path)
			if err != nil {
				return nil, false, err
			}
			position, replaces := positions[hook.name]
			if !replaces {
				position = len(existing)
			}
			hooksObject[hook.name] = slices.Insert(existing, position, any(entries[i]))
			if replaces {
				positions[hook.name]++
			}
		}
	}
	after, err := marshalJSONConfig(root)
	if err != nil {
		return nil, false, fmt.Errorf("encode agent hook config %s: %w", path, err)
	}
	changed := !bytes.Equal(before, after)
	if uninstall && !exists {
		changed = false
	}
	return after, changed, nil
}

func directJSONVersionOne(value any) bool {
	number, ok := value.(json.Number)
	if !ok {
		return false
	}
	parsed, ok := new(big.Rat).SetString(number.String())
	return ok && parsed.Cmp(big.NewRat(1, 1)) == 0
}

// removeOwnedDirectJSONHooks returns the position of the first removed entry for
// each event, so a reinstall does not move an application's hooks after others.
func removeOwnedDirectJSONHooks(hooks map[string]any, owner *ownership, path string) (map[string]int, error) {
	positions := map[string]int{}
	for event, raw := range hooks {
		entries, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("agent hook config %s event %q must be an array", path, event)
		}
		kept := make([]any, 0, len(entries))
		for _, rawEntry := range entries {
			entry, ok := rawEntry.(map[string]any)
			if !ok {
				kept = append(kept, rawEntry)
				continue
			}
			matcher, _ := entry["matcher"].(string)
			if owner.owns(event, matcher, directText(entry), entry, nil) {
				if _, found := positions[event]; !found {
					positions[event] = len(kept)
				}
				continue
			}
			kept = append(kept, rawEntry)
		}
		if len(kept) == 0 {
			delete(hooks, event)
		} else {
			hooks[event] = kept
		}
	}
	return positions, nil
}

// directText reads a direct entry: each of its command, bash and powershell
// fields on its own for the marker, and all of them keyed by field name for
// the fingerprint.
func directText(entry map[string]any) hookText {
	command, _ := entry["command"].(string)
	bash, _ := entry["bash"].(string)
	powershell, _ := entry["powershell"].(string)
	var fields []string
	for _, value := range []string{command, bash, powershell} {
		if value != "" {
			fields = append(fields, value)
		}
	}
	variants := []func() ([]string, error){
		commandVariant(entry, "command", nativeHookWords),
		commandVariant(entry, "bash", posixHookWords),
		commandVariant(entry, "powershell", powerShellHookWords),
	}
	return hookText{
		variants: variants,
		fold:     []bool{runtime.GOOS == "windows", false, true},
		command:  strings.Join(fields, " "),
		printKey: "command\x00" + command + "\x00bash\x00" + bash + "\x00powershell\x00" + powershell,
		markers:  fields,
		shell:    fields,
	}
}
