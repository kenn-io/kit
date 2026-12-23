package agentmcp

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/internal/ownership"
	"gopkg.in/yaml.v3"
)

func planDocument(agent Agent, original []byte, name string, entry map[string]any, owned string, replace, checkOnly bool) (plan, error) {
	bom := []byte("\ufeff")
	if content, found := bytes.CutPrefix(original, bom); found && agent == AgentCodex {
		result, err := planDocument(agent, content, name, entry, owned, replace, checkOnly)
		if result.data != nil {
			result.data = slices.Concat(bom, result.data)
		}
		return result, err
	}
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
	if value, ok := doc["mcp_servers"]; ok && value != nil {
		var valid bool
		servers, valid = value.(map[string]any)
		if !valid {
			return plan{}, errors.New("mcp_servers must be a mapping")
		}
	}
	previous, present := servers[name]
	fields, _ := previous.(map[string]any)
	manager := ownership.ManagedBy(fields)
	if present {
		if fields != nil {
			fields = maps.Clone(fields)
			dropEmptyFields(fields)
			if agent == AgentCodex && !replace {
				entry = mergeEntry(agent, fields, entry, owned)
			}
			previous = fields
		}
		before, err := encodeDocument(agent, previous)
		if err != nil {
			return plan{}, err
		}
		after, err := encodeDocument(agent, entry)
		if err != nil {
			return plan{}, err
		}
		if bytes.Equal(before, after) {
			return plan{
				data:                 original,
				present:              true,
				previous:             fields,
				written:              entry,
				manager:              manager,
				hasLiteralCredential: documentHasLiteralCredential(servers, name, entry),
			}, nil
		}
	}
	result := plan{
		changed:              true,
		present:              present,
		previous:             fields,
		written:              entry,
		manager:              manager,
		hasLiteralCredential: documentHasLiteralCredential(servers, name, entry),
	}
	if checkOnly {
		return result, nil
	}
	var err error
	if agent == AgentHermes {
		result.data, err = editYAML(original, name, entry, servers)
	} else {
		result.data, err = editTOML(original, name, entry)
	}
	return result, err
}

func documentHasLiteralCredential(servers map[string]any, name string, entry map[string]any) bool {
	if entryHasLiteralCredential(entry) {
		return true
	}
	for otherName, raw := range servers {
		if otherName == name {
			continue
		}
		if fields, ok := raw.(map[string]any); ok && entryHasLiteralCredential(fields) {
			return true
		}
	}
	return false
}

// localOnlyFields and urlOnlyFields are the settings only one kind of
// connection uses. Codex rejects each on the other kind; Claude's headers,
// headersHelper, and oauth apply to URLs only. Codex accepts scopes on a
// command, so they stay.
var (
	localOnlyFields = []string{"env", "env_vars", "cwd"}
	urlOnlyFields   = []string{
		"headers", "headersHelper", "oauth", "http_headers", "env_http_headers",
		"http_headers_helper", "http_headers_helper_env_vars", "bearer_token_env_var",
		"auth", "oauth_resource",
	}
)

// mergeEntry keeps user settings when updating an entry, including across a
// switch between a local command and a URL, or between http and sse.
func mergeEntry(agent Agent, previous, desired map[string]any, owned string) map[string]any {
	_, oldURL := previous["url"]
	_, newURL := desired["url"]
	var stale []string
	if oldURL != newURL {
		stale = localOnlyFields
		if oldURL {
			stale = urlOnlyFields
		}
	}
	merged := maps.Clone(previous)
	maps.DeleteFunc(merged, func(k string, v any) bool {
		return slices.Contains([]string{"command", "args", "url", "type"}, k) || slices.Contains(stale, k) || k == "bearer_token_env_var" && v == owned
	})
	maps.Copy(merged, desired)
	for _, field := range []string{"env", "headers", "http_headers", "env_http_headers"} {
		values := map[string]any{}
		var saved map[string]any
		if !slices.Contains(stale, field) {
			saved, _ = previous[field].(map[string]any)
		}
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
