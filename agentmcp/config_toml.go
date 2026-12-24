package agentmcp

import "go.kenn.io/kit/configedit"

func editTOML(original []byte, name string, entry map[string]any) ([]byte, error) {
	rules := configedit.Rules{CaseSensitive: func([]string) bool { return true }}
	return configedit.Edit(original, rules, func(doc map[string]any) error {
		servers, _ := doc["mcp_servers"].(map[string]any)
		if servers == nil {
			servers = map[string]any{}
			doc["mcp_servers"] = servers
		}
		servers[name] = entry
		return nil
	})
}
