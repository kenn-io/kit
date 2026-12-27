package agenthook

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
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
		if owner.former != nil {
			owner.adopt(hook.name, hook.matcher, directText(owner.former))
		}
		entries[i] = entry
	}
	hooksObject, err := jsonHooksObject(root, path, !uninstall)
	if err != nil {
		return nil, false, err
	}
	slots := hookSlots{}
	if hooksObject != nil {
		slots, err = removeOwnedDirectJSONHooks(hooksObject, owner, path)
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
			hooksObject[hook.name] = slices.Insert(existing, slots.next(hook.name, len(existing)), any(entries[i]))
		}
	}
	after, err := marshalJSONConfig(root)
	if err != nil {
		return nil, false, fmt.Errorf("encode agent hook config %s: %w", path, err)
	}
	changed := !bytes.Equal(before, after)
	if spec.profile.Agent == AgentCursor {
		after = hideCursorComments(after)
		// An earlier kit may have written the same config in the form that Cursor misreads.
		if current, err := os.ReadFile(path); err == nil && !bytes.Equal(current, hideCursorComments(current)) {
			changed = true
		}
	}
	if uninstall && !exists {
		changed = false
	}
	return after, changed, nil
}

// hideCursorComments escapes "//" and "/*" in the strings of a JSON config.
// Cursor deletes what looks like a comment before it parses the file, inside
// strings too, and then runs none of the user's hooks.
func hideCursorComments(config []byte) []byte {
	for range 2 { // The second pass finds the pairs that overlap one, as in "///".
		config = bytes.ReplaceAll(config, []byte("//"), []byte(`/\/`))
	}
	return bytes.ReplaceAll(config, []byte("/*"), []byte(`/\u002a`))
}

func directJSONVersionOne(value any) bool {
	number, ok := value.(json.Number)
	if !ok {
		return false
	}
	parsed, ok := new(big.Rat).SetString(number.String())
	return ok && parsed.Cmp(big.NewRat(1, 1)) == 0
}

// hookSlots holds, for each event, where entries were removed from the list that
// is left. A reinstall refills them, so it does not move hooks past others.
type hookSlots map[string][]int

// next returns where to insert the event's next hook into a list of length n.
func (s hookSlots) next(event string, n int) int {
	free := s[event]
	if len(free) == 0 {
		return n
	}
	for i := range free[1:] {
		free[i+1]++ // The insertion moves the later slots.
	}
	s[event] = free[1:]
	return free[0]
}

func removeOwnedDirectJSONHooks(hooks map[string]any, owner *ownership, path string) (hookSlots, error) {
	slots := hookSlots{}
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
				slots[event] = append(slots[event], len(kept))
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
	return slots, nil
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
