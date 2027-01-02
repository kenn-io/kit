package agenthook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"

	"github.com/tailscale/hujson"
	ownstore "go.kenn.io/kit/internal/ownership"
)

func planNestedJSONConfig(
	spec profileSpec,
	path string,
	owner *ownership,
	command, commandWindows string,
	argv []string,
	hooks []nativeHook,
	uninstall bool, dir string, replaceMoved bool,
) ([]byte, bool, error) {
	root, exists, err := readJSONConfig(path)
	if err != nil {
		return nil, false, err
	}
	before, err := marshalJSONConfig(root)
	if err != nil {
		return nil, false, fmt.Errorf("encode existing agent hook config %s: %w", path, err)
	}
	if !uninstall && len(root) == 0 {
		maps.Copy(root, spec.newConfigFields)
	}
	// Droid's settings files keep the events under "hooks".
	topLevel := spec.profile.Agent == AgentDroid && !strings.HasPrefix(filepath.Base(path), "settings.")
	var inSettings map[string]any
	if topLevel {
		if inSettings, err = liftDroidHooks(root, path, exists, hooks, uninstall); err != nil {
			return nil, false, err
		}
	}
	if err := applyNestedJSONHooks(
		root, path, owner, command, commandWindows, argv, hooks, uninstall, dir, nestedPolicy{
			topLevel:      topLevel,
			codex:         spec.profile.Agent == AgentCodex,
			preserveMoved: !replaceMoved && (spec.profile.Agent == AgentClaude || spec.profile.Agent == AgentCodex),
		},
	); err != nil {
		return nil, false, err
	}
	if uninstall {
		for event, entries := range inSettings {
			if event != "hooksDisabled" && reflect.DeepEqual(root[event], entries) {
				delete(root, event) // Give settings.json the event back.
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

// applyNestedJSONHooks replaces the commands owner claims in root's
// Claude-style hooks object, or in root itself when policy says so, or removes them on uninstall, where hooks only
// name the entries to adopt.
func applyNestedJSONHooks(
	root map[string]any,
	path string,
	owner *ownership,
	command, commandWindows string,
	argv []string,
	hooks []nativeHook,
	uninstall bool, dir string, policy nestedPolicy,
) error {
	hooksObject := root
	if !policy.topLevel {
		var err error
		if hooksObject, err = jsonHooksObject(root, path, !uninstall); err != nil {
			return err
		}
	}
	if hooksObject == nil {
		return nil
	}
	desired := map[string][]map[string]any{}
	for _, hook := range hooks {
		entry := map[string]any{}
		if hook.matcher != "" {
			entry["matcher"] = hook.matcher
		}
		handler := map[string]any{
			"type":    "command",
			"command": command,
		}
		if len(argv) > 0 {
			handler["command"] = argv[0]
			handler["args"] = argv[1:]
		} else if commandWindows != "" {
			handler["commandWindows"] = commandWindows
		}
		if policy.codex && hook.statusMessage != "" {
			handler["statusMessage"] = hook.statusMessage
		}
		if hook.timeout > 0 {
			handler["timeout"] = hook.timeout
		}
		entry["hooks"] = []any{handler}
		owner.adopt(hook.name, hook.matcher, nestedText(handler))
		if owner.former != nil {
			owner.adopt(hook.name, hook.matcher, nestedText(owner.former))
		}
		if hook.formerMatcher != "" && !owner.hasRecord() {
			// Earlier kit versions wrote the narrower shell matcher before
			// expanding it (for example Bash -> Bash|PowerShell on Windows).
			owner.adopt(hook.name, hook.formerMatcher, nestedText(handler))
			if owner.former != nil {
				owner.adopt(hook.name, hook.formerMatcher, nestedText(owner.former))
			}
		}
		desired[hook.name] = append(desired[hook.name], entry)
	}
	if uninstall {
		clear(desired)
	}
	return reconcileOwnedJSONHooks(hooksObject, desired, owner, path, dir, policy)
}

func readJSONConfig(path string) (map[string]any, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]any{}, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read agent hook config %s: %w", path, err)
	}
	root, err := decodeJSONConfig(path, data)
	if err != nil {
		return nil, false, err
	}
	return root, true, nil
}

func decodeJSONConfig(path string, data []byte) (map[string]any, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return map[string]any{}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var root map[string]any
	if value, err := hujson.Parse(data); err == nil && !value.IsStandard() {
		return nil, fmt.Errorf("agent hook config %s has comments or trailing commas, which an install would delete; remove them first", path)
	}
	if err := decoder.Decode(&root); err != nil {
		return nil, fmt.Errorf("decode agent hook config %s: %w", path, err)
	}
	if root == nil {
		root = map[string]any{}
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		return nil, fmt.Errorf("decode agent hook config %s: %w", path, err)
	}
	return root, nil
}

func marshalJSONConfig(root map[string]any) ([]byte, error) {
	var data bytes.Buffer
	encoder := json.NewEncoder(&data)
	encoder.SetEscapeHTML(false) // Keep &, <, and > in the user's commands readable.
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(root); err != nil {
		return nil, err
	}
	return data.Bytes(), nil
}

func jsonHooksObject(root map[string]any, path string, create bool) (map[string]any, error) {
	raw, ok := root["hooks"]
	if !ok || raw == nil {
		if !create {
			return nil, nil
		}
		hooks := map[string]any{}
		root["hooks"] = hooks
		return hooks, nil
	}
	hooks, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("agent hook config %s field %q must be an object", path, "hooks")
	}
	return hooks, nil
}

func jsonEventEntries(hooks map[string]any, event, path string) ([]any, error) {
	raw, ok := hooks[event]
	if !ok || raw == nil {
		return nil, nil
	}
	entries, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("agent hook config %s event %q must be an array", path, event)
	}
	return entries, nil
}

// reconcileOwnedJSONHooks matches event/matcher registrations first, then uses
// owned single-handler groups for changed matchers before appending registrations.
// A slot keeps its handler when only a resolving executable path differs.
func reconcileOwnedJSONHooks(hooks map[string]any, desired map[string][]map[string]any, owner *ownership, path, dir string, policy nestedPolicy) error {
	for event, raw := range hooks {
		if policy.topLevel && event == "hooksDisabled" {
			continue // Droid's off switch sits beside the events.
		}
		entries, ok := raw.([]any)
		if !ok {
			return fmt.Errorf("agent hook config %s event %q must be an array", path, event)
		}
		type slot struct {
			entry    map[string]any
			handlers []any
			index    int
			desired  map[string]any
			wasOwned bool
		}
		var slots []slot
		removed := new(struct{})
		used := make([]bool, len(desired[event]))
		for _, rawEntry := range entries {
			entry, ok := rawEntry.(map[string]any)
			if !ok || entry["hooks"] == nil {
				continue
			}
			handlers, ok := entry["hooks"].([]any)
			if !ok {
				return fmt.Errorf("agent hook config %s event %q entry hooks must be an array", path, event)
			}
			matcher, _ := entry["matcher"].(string)
			for i, raw := range handlers {
				handler, _ := raw.(map[string]any)
				text := nestedText(raw)
				if !owner.owns(event, matcher, text, handler, entry) {
					continue
				}
				slots = append(slots, slot{
					entry:    entry,
					handlers: handlers,
					index:    i,
					wasOwned: owner.previouslyOwned(event, matcher, text, handler, entry),
				})
			}
		}
		// Reserve matching moved handlers before assigning free slots. Never
		// reuse a group that carries another manager's _managedBy tag; leaving
		// its slot unassigned removes the taken-over handler from the foreign
		// group while the append pass writes the replacement in an untagged group.
		for _, strict := range []bool{policy.preserveMoved || policy.codex, false} {
			for i := range slots {
				owned := &slots[i]
				if owned.desired != nil || ownstore.ManagedBy(owned.entry) != "" {
					continue
				}
				existing, _ := owned.handlers[owned.index].(map[string]any)
				for j, hook := range desired[event] {
					matcher, _ := hook["matcher"].(string)
					existingMatcher, _ := owned.entry["matcher"].(string)
					desiredHandler := hook["hooks"].([]any)[0].(map[string]any)
					if !used[j] && matcher == existingMatcher && (!strict || (owned.wasOwned && policy.keepHandler(existing, desiredHandler, dir))) {
						owned.desired, used[j] = hook, true
						break
					}
				}
			}
		}
		var displaced []map[string]any
		for _, owned := range slots {
			if owned.desired == nil && len(owned.handlers) == 1 && ownstore.ManagedBy(owned.entry) == "" {
				for j, hook := range desired[event] {
					if !used[j] {
						owned.desired = hook
						used[j] = true
						if matcher, ok := hook["matcher"]; ok {
							owned.entry["matcher"] = matcher
						} else {
							delete(owned.entry, "matcher")
						}
						break
					}
				}
			}
			existing, _ := owned.handlers[owned.index].(map[string]any)
			owned.handlers[owned.index] = removed
			if owned.desired == nil && policy.codex && len(owned.handlers) > 1 && ownstore.ManagedBy(owned.entry) == "" {
				// A shared group keeps its matcher. Carry the label to the new group.
				displaced = append(displaced, existing)
			}
			if owned.desired != nil {
				desiredHandler := owned.desired["hooks"].([]any)[0].(map[string]any)
				// Preserve moved executables only for previously owned slots; a
				// --replace takeover always writes the requested handler.
				if owned.wasOwned && policy.keepHandler(existing, desiredHandler, dir) {
					owned.handlers[owned.index] = existing
				} else {
					if policy.codex {
						copyStatusMessage(desiredHandler, existing)
					}
					owned.handlers[owned.index] = desiredHandler
				}
				keepJSONHook(owner, event, owned.desired, owned.handlers[owned.index])
			}
		}
		keptEntries := make([]any, 0, len(entries))
		emptied := false
		for _, rawEntry := range entries {
			entry, ok := rawEntry.(map[string]any)
			if ok && entry["hooks"] != nil {
				handlers := entry["hooks"].([]any)
				kept := make([]any, 0, len(handlers))
				for _, handler := range handlers {
					if handler != removed {
						kept = append(kept, handler)
					}
				}
				if len(kept) == 0 && len(handlers) > 0 {
					if policy.codex {
						emptied = true
						keptEntries = append(keptEntries, map[string]any{"hooks": []any{}})
					}
					continue
				}
				entry["hooks"] = kept
			}
			keptEntries = append(keptEntries, rawEntry)
		}
		for i, hook := range desired[event] {
			if !used[i] {
				if len(displaced) > 0 {
					copyStatusMessage(hook["hooks"].([]any)[0].(map[string]any), displaced[0])
					displaced = displaced[1:]
				}
				keptEntries = append(keptEntries, hook)
				keepJSONHook(owner, event, hook, hook["hooks"].([]any)[0])
			}
		}
		for emptied && len(keptEntries) > 0 && emptyCodexGroup(keptEntries[len(keptEntries)-1]) {
			keptEntries = keptEntries[:len(keptEntries)-1]
		}
		if len(keptEntries) == 0 {
			if len(entries) > 0 || !policy.topLevel { // Droid's empty list turns off settings.json's.
				delete(hooks, event)
			}
		} else {
			hooks[event] = keptEntries
		}
		delete(desired, event)
	}
	for event, entries := range desired {
		for _, entry := range entries {
			current, _ := hooks[event].([]any)
			hooks[event] = append(current, entry)
			keepJSONHook(owner, event, entry, entry["hooks"].([]any)[0])
		}
	}
	return nil
}

// emptyCodexGroup reports whether entry is the empty group that stands in for a
// removed one. Codex remembers which hooks the user approved or disabled by their
// position, so no other hook may take that place:
// https://github.com/openai/codex/blob/main/codex-rs/hooks/src/engine/discovery.rs
func emptyCodexGroup(entry any) bool {
	group, _ := entry.(map[string]any)
	handlers, ok := group["hooks"].([]any)
	return ok && len(group) == 1 && len(handlers) == 0
}

// keepJSONHook records a handler the written config holds in entry.
func keepJSONHook(owner *ownership, event string, entry map[string]any, handler any) {
	matcher, _ := entry["matcher"].(string)
	owner.keep(event, matcher, nestedText(handler).print())
}

// nestedText reads a nested handler: an exec-form one preserves argv
// boundaries in printKey while showing single-space joined words, and never
// treats exec arguments as shell comments. Both command and commandWindows are
// checked independently for the ownership marker.
func nestedText(raw any) hookText {
	handler, _ := raw.(map[string]any)
	command, _ := handler["command"].(string)
	windows, _ := handler["commandWindows"].(string)
	if args, exec := handler["args"]; exec {
		words, _ := execWords(command, args)
		joined := strings.Join(words, " ")
		markers := []string{joined}
		var shell []string
		if windows != "" {
			markers = append(markers, windows)
			shell = []string{windows}
		}
		variants := []func() ([]string, error){func() ([]string, error) { return execWords(command, args) }, commandVariant(handler, "commandWindows", powerShellHookWords)}
		return hookText{
			variants: variants,
			fold:     []bool{runtime.GOOS == "windows", true},
			command:  joined,
			printKey: "exec\x00" + strings.Join(words, "\x00") + "\x00win\x00" + windows,
			windows:  windows,
			markers:  markers,
			shell:    shell,
		}
	}
	text := shellText(command)
	text.variants = []func() ([]string, error){commandVariant(handler, "command", nestedHookWords), commandVariant(handler, "commandWindows", powerShellHookWords)}
	text.fold = []bool{strings.HasPrefix(command, "& "), true}
	text.printKey = "shell\x00" + command + "\x00win\x00" + windows
	text.windows = windows
	if windows != "" {
		text.markers = append(text.markers, windows)
		text.shell = append(text.shell, windows)
	}
	return text
}

// lookupHookExecutable resolves a relative executable path from dir, or from
// the process directory when dir is empty, and other names through PATH,
// whose relative entries also resolve from dir.
func lookupHookExecutable(dir, executable string) error {
	if !filepath.IsAbs(executable) && strings.ContainsAny(executable, `/\`) {
		path, err := filepath.Abs(filepath.Join(dir, executable))
		if err != nil {
			return err
		}
		executable = path
	}
	return searchHookPath(dir, executable)
}

// searchHookPath looks up executable as given when it has a path separator,
// and otherwise in each PATH entry, resolving relative entries from dir.
func searchHookPath(dir, executable string) error {
	if strings.ContainsAny(executable, `/\`) {
		_, err := exec.LookPath(executable)
		return err
	}
	for _, entry := range filepath.SplitList(os.Getenv("PATH")) {
		path := filepath.Join(entry, executable)
		if !filepath.IsAbs(entry) {
			abs, err := filepath.Abs(filepath.Join(dir, path))
			if err != nil {
				continue
			}
			path = abs
		}
		if _, err := exec.LookPath(path); err == nil {
			return nil
		}
	}
	return &exec.Error{Name: executable, Err: exec.ErrNotFound}
}

type nestedPolicy struct {
	topLevel      bool // the config's top level holds the events
	codex         bool
	preserveMoved bool
}

func (p nestedPolicy) keepHandler(existing, desired map[string]any, dir string) bool {
	if p.codex {
		desired = maps.Clone(desired)
		delete(desired, "statusMessage")
		copyStatusMessage(desired, existing)
		// An unchanged command need not resolve on the installing machine.
		if sameHandlerJSON(existing, desired) {
			return true
		}
	}
	return p.preserveMoved && sameMovedHook(existing, desired, dir)
}

func copyStatusMessage(dst, src map[string]any) {
	if label, ok := src["statusMessage"].(string); ok {
		dst["statusMessage"] = label
	}
}

func sameHandlerJSON(a, b map[string]any) bool {
	left, leftErr := json.Marshal(a)
	right, rightErr := json.Marshal(b)
	return leftErr == nil && rightErr == nil && bytes.Equal(left, right)
}

// sameMovedHook keeps an owned handler whose only difference from desired is
// an executable path that resolves from dir.
func sameMovedHook(existing, desired map[string]any, dir string) bool {
	oldWords, err := hookWords(existing)
	if err != nil {
		return false
	}
	newWords, err := hookWords(desired)
	if err != nil || !slices.Equal(oldWords[1:], newWords[1:]) {
		return false
	}
	if !sameInactiveArguments(existing, desired, oldWords[0], newWords[0]) {
		return false
	}
	oldCopy, newCopy := maps.Clone(existing), maps.Clone(desired)
	for _, key := range []string{"command", "commandWindows", "args"} {
		delete(oldCopy, key)
		delete(newCopy, key)
	}
	return sameHandlerJSON(oldCopy, newCopy) && lookupHookExecutable(dir, oldWords[0]) == nil
}

// sameInactiveArguments reports whether the other platform's command, which
// this platform never runs, is unchanged or names the same moved executable as
// the active command with the same arguments, so a stale or replaced override
// gets rewritten.
func sameInactiveArguments(existing, desired map[string]any, oldExecutable, newExecutable string) bool {
	if _, exec := existing["args"]; exec {
		// An exec-form handler has no shell command to compare.
		return true
	}
	key, words := "commandWindows", powerShellHookWords
	if runtime.GOOS == "windows" {
		key, words = "command", posixHookWords
	}
	oldCommand, _ := existing[key].(string)
	newCommand, _ := desired[key].(string)
	if oldCommand == newCommand {
		return true
	}
	oldWords, oldErr := words(oldCommand)
	newWords, newErr := words(newCommand)
	return oldErr == nil && newErr == nil && slices.Equal(oldWords[1:], newWords[1:]) &&
		oldWords[0] == oldExecutable && newWords[0] == newExecutable
}

// hookWords returns a handler's executable followed by its arguments.
func hookWords(handler map[string]any) ([]string, error) {
	command, _ := handler["command"].(string)
	args, ok := handler["args"]
	if !ok {
		windows, _ := handler["commandWindows"].(string)
		return rawHookWords(command, windows)
	}
	return execWords(command, args)
}

// execWords returns an exec-form command followed by its arguments, which are
// []any when decoded and []string when built. An argument that is not a
// string is an empty word and an error.
func execWords(command string, args any) ([]string, error) {
	words := []string{command}
	switch values := args.(type) {
	case []string:
		return append(words, values...), nil
	case []any:
		var err error
		for _, value := range values {
			arg, ok := value.(string)
			if !ok {
				err = errors.New("hook arguments must be strings")
			}
			words = append(words, arg)
		}
		return words, err
	default:
		return words, errors.New("hook arguments must be an array")
	}
}
