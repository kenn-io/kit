package agentmcp

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"slices"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/internal/ownership"
	"gopkg.in/yaml.v3"
)

func planDocument(agent Agent, original []byte, name string, entry map[string]any, replace, checkOnly bool) (plan, error) {
	doc := map[string]any{}
	if len(original) > 0 {
		if agent == AgentCodex {
			if _, err := toml.Decode(string(original), &doc); err != nil {
				return plan{}, err
			}
		} else {
			decoder := yaml.NewDecoder(bytes.NewReader(original))
			if err := decoder.Decode(&doc); errors.Is(err, io.EOF) {
				doc = map[string]any{}
			} else if err != nil {
				return plan{}, err
			}
			var extra yaml.Node
			if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
				return plan{}, errors.New("MCP config must contain one YAML document")
			}
		}
		if doc == nil {
			return plan{}, errors.New("MCP config must be a mapping")
		}
	}
	servers := map[string]any{}
	if value, ok := doc["mcp_servers"]; ok {
		var valid bool
		servers, valid = value.(map[string]any)
		if !valid {
			return plan{}, errors.New("mcp_servers must be a mapping")
		}
	}
	previous, present := servers[name]
	fields, _ := previous.(map[string]any)
	manager := ownership.ManagedBy(fields)
	if agent == AgentCodex && present && manager == "" {
		manager = tomlManager(original, name)
	}
	if present {
		if fields != nil {
			normalized := maps.Clone(fields)
			dropEmptyFields(normalized)
			if agent == AgentCodex && !replace {
				entry = mergeEntry(agent, normalized, entry)
			}
			previous = normalized
		}
		before, err := encodeDocument(agent, previous)
		if err != nil {
			return plan{}, err
		}
		after, err := encodeDocument(agent, entry)
		if err != nil {
			return plan{}, err
		}
		// A takeover rewrites an equal entry to drop its manager marker.
		if bytes.Equal(before, after) && !(replace && manager != "") {
			return plan{data: original, present: true, previous: fields, written: entry, manager: manager}, nil
		}
	}
	result := plan{changed: true, present: present, previous: fields, written: entry, manager: manager}
	if checkOnly {
		return result, nil
	}
	var err error
	if agent == AgentHermes {
		result.data, err = editYAML(original, name, entry, servers)
	} else {
		result.data, err = editTOML(original, name, entry, replace)
	}
	return result, err
}

// mergeEntry updates an owned entry on the same transport: it replaces the
// values the application writes (replacedKeys) and keeps every other setting.
// A transport change replaces the entry whole.
func mergeEntry(agent Agent, previous, desired map[string]any) map[string]any {
	_, oldURL := previous["url"]
	_, newURL := desired["url"]
	oldType, _ := previous["type"].(string)
	newType, _ := desired["type"].(string)
	if oldURL != newURL || (agent == AgentClaude && oldURL && oldType != newType) {
		return desired
	}
	merged := maps.Clone(previous)
	maps.DeleteFunc(merged, func(key string, _ any) bool { return slices.Contains(replacedKeys, key) })
	maps.Copy(merged, desired)
	return merged
}

// dropEmptyFields removes the empty args and env written by agent add commands.
func dropEmptyFields(fields map[string]any) {
	if args, ok := fields["args"].([]any); ok && len(args) == 0 {
		delete(fields, "args")
	}
	if env, ok := fields["env"].(map[string]any); ok && len(env) == 0 {
		delete(fields, "env")
	}
}

func encodeDocument(agent Agent, value any) ([]byte, error) {
	if agent == AgentHermes {
		return yaml.Marshal(value)
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(value); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
