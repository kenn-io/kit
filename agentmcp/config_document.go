package agentmcp

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/creachadair/tomledit"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/internal/ownership"
	"gopkg.in/yaml.v3"
)

func planDocument(agent Agent, original []byte, name string, entry map[string]any, owned string, replace, checkOnly bool) (plan, error) {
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
	var tomlDoc *tomledit.Document
	if agent == AgentCodex {
		var err error
		tomlDoc, err = tomledit.Parse(bytes.NewReader(original))
		if err != nil {
			return plan{}, err
		}
	}
	manager := ownership.ManagedBy(fields)
	if agent == AgentCodex && present && manager == "" {
		manager = tomlManager(tomlDoc, name)
	}
	if present {
		if fields != nil {
			normalized := maps.Clone(fields)
			dropEmptyFields(normalized)
			if agent == AgentCodex && !replace {
				entry = mergeEntry(agent, normalized, entry, owned)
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
		result.data, err = editTOML(tomlDoc, name, entry, replace)
	}
	return result, err
}

// mergeEntry keeps user settings when updating an entry on the same transport.
func mergeEntry(agent Agent, previous, desired map[string]any, owned string) map[string]any {
	_, oldURL := previous["url"]
	_, newURL := desired["url"]
	oldType, _ := previous["type"].(string)
	newType, _ := desired["type"].(string)
	if oldURL != newURL || (agent == AgentClaude && oldURL && oldType != newType) {
		return desired
	}
	merged := maps.Clone(previous)
	maps.DeleteFunc(merged, func(k string, v any) bool {
		return slices.Contains([]string{"command", "args", "url", "type"}, k) || k == "bearer_token_env_var" && v == owned
	})
	maps.Copy(merged, desired)
	for _, field := range []string{"env", "headers", "http_headers", "env_http_headers"} {
		values := map[string]any{}
		saved, _ := previous[field].(map[string]any)
		maps.Copy(values, saved)
		claudeHeaders := agent == AgentClaude && field == "headers"
		codexBearer := strings.HasSuffix(field, "http_headers") && desired["bearer_token_env_var"] != nil
		maps.DeleteFunc(values, func(k string, v any) bool {
			return strings.EqualFold(k, "Authorization") && (codexBearer || claudeHeaders && v == "Bearer ${"+owned+"}")
		})
		supplied, ok := desired[strings.TrimPrefix(field, "env_")].(map[string]string)
		for key, value := range supplied {
			maps.DeleteFunc(values, func(old string, _ any) bool {
				return field != "env" && strings.EqualFold(old, key)
			})
			if strings.HasSuffix(field, "http_headers") && strings.EqualFold(key, "Authorization") {
				delete(merged, "bearer_token_env_var")
			}
			if field != "env_http_headers" {
				values[key] = value
			}
		}
		if len(values) != 0 && (ok || claudeHeaders || codexBearer) {
			merged[field] = values
		} else if ok || claudeHeaders || codexBearer {
			delete(merged, field)
		}
	}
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
