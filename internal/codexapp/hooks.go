package codexapp

import (
	"encoding/json/jsontext"
	"fmt"
)

// Hook is a hook reported by Codex's discovery API.
type Hook struct {
	Key         string `json:"key"`
	EventName   string `json:"eventName"`
	Command     string `json:"command"`
	Source      string `json:"source"`
	SourcePath  string `json:"sourcePath"`
	CurrentHash string `json:"currentHash"`
	TrustStatus string `json:"trustStatus"`
	Enabled     bool   `json:"enabled"`
}

// ListHooks returns discovery results for one workspace.
func ListHooks(client *Client, cwd string) ([]Hook, []jsontext.Value, error) {
	var listed struct {
		Data []struct {
			Hooks  []Hook           `json:"hooks"`
			Errors []jsontext.Value `json:"errors"`
		} `json:"data"`
	}
	if err := client.Call("hooks/list", map[string]any{"cwds": []string{cwd}}, &listed); err != nil {
		return nil, nil, err
	}
	if len(listed.Data) != 1 {
		return nil, nil, fmt.Errorf("Codex didn't report hooks for this folder")
	}
	return listed.Data[0].Hooks, listed.Data[0].Errors, nil
}
