package agenthook

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"go.kenn.io/kit/internal/yamlio"
)

type hermesHook struct {
	Matcher string               `yaml:"matcher,omitempty"`
	Command string               `yaml:"command"`
	Timeout int                  `yaml:"timeout,omitempty"`
	Extra   map[string]yaml.Node `yaml:",inline"`
}

// hermesFormerSessionEndEvent is the native event earlier kit versions used
// for EventSessionEnd before moving to on_session_finalize.
const hermesFormerSessionEndEvent = "on_session_end"

// hermesHooks uses Claude-style field names as the package-facing vocabulary
// and YAML tags as the single source of truth for Hermes' native event names.
// pre_verify runs only after the agent changed code; on_session_finalize runs
// on session teardown rather than after every turn:
// https://hermes-agent.nousresearch.com/docs/user-guide/features/hooks#on_session_finalize
type hermesHooks struct {
	SessionStart      []hermesHook            `yaml:"on_session_start,omitempty"`
	UserPromptSubmit  []hermesHook            `yaml:"pre_llm_call,omitempty"`
	PreToolUse        []hermesHook            `yaml:"pre_tool_call,omitempty"`
	PostToolUse       []hermesHook            `yaml:"post_tool_call,omitempty"`
	PermissionRequest []hermesHook            `yaml:"pre_approval_request,omitempty"`
	Stop              []hermesHook            `yaml:"pre_verify,omitempty"`
	SessionEnd        []hermesHook            `yaml:"on_session_finalize,omitempty"`
	Extra             map[string][]hermesHook `yaml:",inline"`
}

var hermesSupportedEvents = []Event{
	EventSessionStart,
	EventUserPromptSubmit,
	EventPreToolUse,
	EventPostToolUse,
	EventPermissionRequest,
	EventStop,
	EventSessionEnd,
}

func hermesProfile() profileSpec {
	spec := newProfileSpec(
		Profile{
			Agent: AgentHermes, DisplayName: "Hermes Agent",
			ConfigEnvironment: "HERMES_HOME", ConfigFilename: "config.yaml",
			SupportedEvents: hermesSupportedEvents,
		},
		formatHermesYAML,
		"terminal",
		hermesDefaultDir,
	)
	spec.eventName = hermesEventName
	spec.responseFormat = responseHermes
	// Hermes lifecycle payloads define neither a Claude SessionStart source nor
	// a Claude SessionEnd reason:
	// https://github.com/NousResearch/hermes-agent/blob/main/hermes_cli/hooks.py#L151-L162
	spec.sessionSourceRequirement = inputOptional
	spec.sessionEndReasonRequirement = inputOptional
	return spec
}

func hermesEventName(event Event) string {
	field, ok := reflect.TypeFor[hermesHooks]().FieldByName(string(event))
	if !ok {
		return string(event)
	}
	name, _, _ := strings.Cut(field.Tag.Get("yaml"), ",")
	if name == "" {
		return string(event)
	}
	return name
}

func planHermesConfig(
	path string,
	owner *ownership,
	command string,
	hooks []nativeHook,
	uninstall bool,
) ([]byte, bool, error) {
	document, exists, err := readHermesConfig(path)
	if err != nil {
		return nil, false, err
	}
	before, err := yamlio.Encode(document, 0)
	if err != nil {
		return nil, false, fmt.Errorf("encode existing Hermes config %s: %w", path, err)
	}
	for _, hook := range hooks {
		text := shellText(command)
		owner.want(hook.name, hook.matcher, text)
		if hook.event == EventSessionEnd && !owner.hasRecord() {
			// Earlier kit versions installed SessionEnd under on_session_end. With
			// a record, any other entry there is one the application added itself.
			owner.adopt(hermesFormerSessionEndEvent, hook.matcher, text)
		}
	}
	root := document.Content[0]
	hooksNode, err := yamlMappingField(root, "hooks", path, !uninstall)
	if err != nil {
		return nil, false, err
	}
	if hooksNode != nil {
		retainedEvents := map[string]struct{}{}
		if !uninstall {
			for _, hook := range hooks {
				retainedEvents[hook.name] = struct{}{}
				if inherited := yamlResolvedField(hooksNode, hook.name); inherited != nil && inherited.Tag != "!!null" && yamlField(hooksNode, hook.name) == nil {
					// A new list replaces the one from a merge key, so start with a copy.
					hooksNode.Content = append(hooksNode.Content,
						&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: hook.name}, cloneResolvedYAMLNode(inherited),
					)
				}
			}
		}
		slots, err := removeOwnedHermesHookNodes(root, hooksNode, owner, path, retainedEvents)
		if err != nil {
			return nil, false, err
		}
		if !uninstall {
			for _, hook := range hooks {
				if err := insertHermesHookNode(hooksNode, slots, hook.name, hermesHook{
					Matcher: hook.matcher,
					Command: command,
					Timeout: hook.timeout,
				}, path); err != nil {
					return nil, false, err
				}
			}
		}
	}
	after, err := yamlio.Encode(document, 0)
	if err != nil {
		return nil, false, fmt.Errorf("encode Hermes config %s: %w", path, err)
	}
	changed := !bytes.Equal(before, after)
	if uninstall && !exists {
		changed = false
	}
	return after, changed, nil
}

func removeOwnedHermesHookNodes(
	root *yaml.Node,
	hooks *yaml.Node,
	owner *ownership,
	path string,
	retainedEvents map[string]struct{},
) (hookSlots, error) {
	type eventPlan struct {
		event   *yaml.Node
		entries *yaml.Node
		target  *yaml.Node
		owned   []bool
		removed bool
	}
	plans := make([]eventPlan, 0, len(hooks.Content)/2)
	mutatedTargets := map[*yaml.Node]bool{}
	anyMutated := len(retainedEvents) > 0
	// Pass 1: evaluate ownership against the unmutated document so an earlier
	// event cannot empty an anchored list before a later alias is checked.
	for i := 0; i+1 < len(hooks.Content); i += 2 {
		event := hooks.Content[i]
		entries := hooks.Content[i+1]
		if slices.ContainsFunc(plans, func(p eventPlan) bool { return p.event.Value == event.Value }) {
			return nil, fmt.Errorf("Hermes config %s lists event %q twice", path, event.Value)
		}
		resolvedEntries := resolveYAMLAlias(entries)
		if resolvedEntries == nil || resolvedEntries.Kind != yaml.SequenceNode {
			if isHermesEventName(event.Value) {
				return nil, fmt.Errorf(
					"Hermes config %s event %q must be an array", path, event.Value,
				)
			}
			plans = append(plans, eventPlan{event: event, entries: entries})
			continue
		}
		owned := make([]bool, len(resolvedEntries.Content))
		removed := false
		for j, entry := range resolvedEntries.Content {
			owned[j] = ownsHermesHook(owner, event.Value, entry)
			removed = removed || owned[j]
		}
		_, willAppend := retainedEvents[event.Value]
		if removed {
			anyMutated = true
		}
		if (removed || willAppend) && entries.Kind != yaml.AliasNode {
			mutatedTargets[resolvedEntries] = true
		}
		plans = append(plans, eventPlan{
			event:   event,
			entries: entries,
			target:  resolvedEntries,
			owned:   owned,
			removed: removed,
		})
	}
	// Pass 2: materialize aliases that lose or gain entries, point at a mutated
	// list or enclosing hooks anchor, or reference any anchor inside a removed
	// hook entry anywhere in the document before any node is mutated.
	removedNodes := map[*yaml.Node]bool{}
	affectedNodes := map[*yaml.Node]bool{}
	if anyMutated {
		affectedNodes[hooks] = true
	}
	for target := range mutatedTargets {
		affectedNodes[target] = true
	}
	for _, p := range plans {
		if !p.removed || p.entries.Kind == yaml.AliasNode {
			continue
		}
		for j, entry := range p.target.Content {
			if p.owned[j] {
				collectYAMLNodes(entry, removedNodes)
				collectYAMLNodes(entry, affectedNodes)
			}
		}
	}
	for _, p := range plans {
		_, willAppend := retainedEvents[p.event.Value]
		if p.entries.Kind == yaml.AliasNode && (p.removed || willAppend || mutatedTargets[p.target]) {
			materializeYAMLAlias(p.entries)
		}
	}
	if len(affectedNodes) > 0 {
		materializeAliasesTo(root, affectedNodes, removedNodes)
	}
	// Pass 3: apply removals and drop empty unannotated event entries.
	slots := hookSlots{}
	keptPairs := make([]*yaml.Node, 0, len(hooks.Content))
	for _, p := range plans {
		if p.removed {
			kept := make([]*yaml.Node, 0, len(p.entries.Content))
			for j, entry := range p.entries.Content {
				if p.owned[j] {
					slots[p.event.Value] = append(slots[p.event.Value], len(kept))
				} else {
					kept = append(kept, entry)
				}
			}
			p.entries.Content = kept
			_, retainEmpty := retainedEvents[p.event.Value]
			if len(kept) == 0 && !retainEmpty &&
				!yamlNodeHasMetadata(p.event) && !yamlNodeHasMetadata(p.entries) {
				continue
			}
		}
		keptPairs = append(keptPairs, p.event, p.entries)
	}
	hooks.Content = keptPairs
	return slots, nil
}

// ownsHermesHook reports whether owner claims a Hermes hook entry.
func ownsHermesHook(owner *ownership, event string, entry *yaml.Node) bool {
	fields := map[string]any{}
	for _, name := range []string{"command", "matcher", "_managedBy"} {
		if node := yamlResolvedField(entry, name); node != nil && node.Kind == yaml.ScalarNode {
			var value any
			if node.Decode(&value) == nil {
				fields[name] = value
			}
		}
	}
	command, ok := fields["command"].(string)
	matcher, _ := fields["matcher"].(string)
	return ok && owner.owns(event, matcher, shellText(command), hermesManagerFields(fields), nil)
}

// hermesManagerFields converts decoded YAML scalar managers to their text form.
func hermesManagerFields(fields map[string]any) map[string]any {
	value, ok := fields["_managedBy"]
	if !ok {
		return fields
	}
	var manager string
	switch value.(type) {
	case nil:
		manager = "null"
	case string, bool, int, int64, uint64, float64, time.Time:
		manager = fmt.Sprint(value)
	default:
		return fields
	}
	result := make(map[string]any, len(fields))
	maps.Copy(result, fields)
	result["_managedBy"] = manager
	return result
}

func managerFields(agent Agent, hook map[string]any) map[string]any {
	if agent == AgentHermes {
		return hermesManagerFields(hook)
	}
	return hook
}

func insertHermesHookNode(hooks *yaml.Node, slots hookSlots, event string, hook hermesHook, path string) error {
	entries := yamlField(hooks, event)
	if entries == nil {
		entries = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		hooks.Content = append(hooks.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: event},
			entries,
		)
	}
	if entries.Kind == yaml.AliasNode {
		materialized := cloneResolvedYAMLNode(entries)
		materialized.HeadComment = entries.HeadComment
		materialized.LineComment = entries.LineComment
		materialized.FootComment = entries.FootComment
		*entries = *materialized
	}
	if entries.Kind != yaml.SequenceNode {
		return fmt.Errorf("Hermes config %s event %q must be an array", path, event)
	}
	var encoded yaml.Node
	if err := encoded.Encode(hook); err != nil {
		return fmt.Errorf("encode Hermes hook %q in %s: %w", event, path, err)
	}
	entries.Content = slices.Insert(entries.Content, slots.next(event, len(entries.Content)), &encoded)
	return nil
}

func resolveYAMLAlias(node *yaml.Node) *yaml.Node {
	seen := map[*yaml.Node]struct{}{}
	for node != nil && node.Kind == yaml.AliasNode && node.Alias != nil {
		if _, exists := seen[node]; exists {
			return node
		}
		seen[node] = struct{}{}
		node = node.Alias
	}
	return node
}

func yamlResolvedField(root *yaml.Node, key string) *yaml.Node {
	return yamlResolvedFieldSeen(root, key, map[*yaml.Node]struct{}{})
}

func yamlResolvedFieldSeen(
	root *yaml.Node,
	key string,
	seen map[*yaml.Node]struct{},
) *yaml.Node {
	root = resolveYAMLAlias(root)
	if root == nil || root.Kind != yaml.MappingNode {
		return nil
	}
	if _, exists := seen[root]; exists {
		return nil
	}
	seen[root] = struct{}{}
	defer delete(seen, root)
	if value := yamlField(root, key); value != nil {
		return resolveYAMLAlias(value)
	}
	merge := resolveYAMLAlias(yamlMergeValue(root))
	if merge == nil {
		return nil
	}
	if merge.Kind == yaml.SequenceNode {
		for _, candidate := range merge.Content {
			if value := yamlResolvedFieldSeen(candidate, key, seen); value != nil {
				return value
			}
		}
		return nil
	}
	return yamlResolvedFieldSeen(merge, key, seen)
}

func cloneResolvedYAMLNode(node *yaml.Node) *yaml.Node {
	node = resolveYAMLAlias(node)
	if node == nil {
		return &yaml.Node{}
	}
	clone := *node
	clone.Anchor = ""
	clone.Alias = nil
	clone.Content = make([]*yaml.Node, 0, len(node.Content))
	for _, child := range node.Content {
		clone.Content = append(clone.Content, cloneResolvedYAMLNode(child))
	}
	return &clone
}

func collectYAMLNodes(node *yaml.Node, seen map[*yaml.Node]bool) {
	if node == nil || seen[node] {
		return
	}
	seen[node] = true
	for _, child := range node.Content {
		collectYAMLNodes(child, seen)
	}
}

func materializeYAMLAlias(node *yaml.Node) {
	materialized := cloneResolvedYAMLNode(node)
	materialized.HeadComment = node.HeadComment
	materialized.LineComment = node.LineComment
	materialized.FootComment = node.FootComment
	*node = *materialized
}

func materializeAliasesTo(
	node *yaml.Node,
	targets map[*yaml.Node]bool,
	skip map[*yaml.Node]bool,
) {
	if node == nil || skip[node] {
		return
	}
	if node.Kind == yaml.AliasNode {
		if targets[node.Alias] || targets[resolveYAMLAlias(node)] {
			materializeYAMLAlias(node)
		}
		return
	}
	for _, child := range node.Content {
		materializeAliasesTo(child, targets, skip)
	}
}

func yamlNodeHasMetadata(node *yaml.Node) bool {
	return node.Anchor != "" || node.Style != 0 || node.HeadComment != "" ||
		node.LineComment != "" || node.FootComment != ""
}

func isHermesEventName(name string) bool {
	for _, event := range hermesSupportedEvents {
		if hermesEventName(event) == name {
			return true
		}
	}
	return false
}

func readHermesConfig(path string) (*yaml.Node, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return emptyYAMLDocument(), false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read Hermes config %s: %w", path, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return emptyYAMLDocument(), true, nil
	}
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var document yaml.Node
	if err := decoder.Decode(&document); errors.Is(err, io.EOF) {
		// The file holds only comments. Keep them above the new content.
		empty := emptyYAMLDocument()
		empty.HeadComment = strings.TrimSpace(string(data))
		return empty, true, nil
	} else if err != nil {
		return nil, false, fmt.Errorf("decode Hermes config %s: %w", path, err)
	}
	var trailing yaml.Node
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple YAML documents")
		}
		return nil, false, fmt.Errorf("decode Hermes config %s: %w", path, err)
	}
	if document.Kind != yaml.DocumentNode || len(document.Content) != 1 ||
		document.Content[0].Kind != yaml.MappingNode {
		return nil, false, fmt.Errorf("Hermes config %s must contain one YAML object", path)
	}
	return &document, true, nil
}

func emptyYAMLDocument() *yaml.Node {
	return &yaml.Node{
		Kind:    yaml.DocumentNode,
		Content: []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}},
	}
}

func yamlMappingField(root *yaml.Node, key, path string, create bool) (*yaml.Node, error) {
	value := yamlField(root, key)
	if value == nil {
		if !create {
			return nil, nil
		}
		value = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		if inherited := yamlResolvedField(root, key); inherited != nil && inherited.Tag != "!!null" {
			// The new field replaces the one from a merge key, so start with a copy.
			value = cloneResolvedYAMLNode(inherited)
		}
		root.Content = append(root.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value,
		)
	}
	if value.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("Hermes config %s field %q must be an object", path, key)
	}
	return value, nil
}

// yamlMergeValue returns what root's merge key "<<" adds. A quoted "<<" is an
// ordinary key, so a command below it is not a hook.
func yamlMergeValue(root *yaml.Node) *yaml.Node {
	for i := 0; i+1 < len(root.Content); i += 2 {
		if key := root.Content[i]; key.Value == "<<" && key.ShortTag() == "!!merge" {
			return root.Content[i+1]
		}
	}
	return nil
}

func yamlField(root *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == key {
			return root.Content[i+1]
		}
	}
	return nil
}
