package codexapp

import (
	"context"
	"encoding/json/jsontext"
	"fmt"

	"github.com/BurntSushi/toml"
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

// Observation describes the native hooks belonging to one checked registration.
type Observation struct {
	Path, Marker, Workspace string
	Known                   bool
	Hooks                   []Hook
}

type observerKey struct{}

// WithObserver attaches an observation callback to checks in this call.
func WithObserver(ctx context.Context, observe func(Observation)) context.Context {
	return context.WithValue(ctx, observerKey{}, observe)
}

// Observing reports whether a check has an interested caller.
func Observing(ctx context.Context) bool {
	_, ok := ctx.Value(observerKey{}).(func(Observation))
	return ok
}

// Observe delivers a check's result to its caller, if requested.
func Observe(ctx context.Context, observation Observation) {
	if observe, ok := ctx.Value(observerKey{}).(func(Observation)); ok {
		observe(observation)
	}
}

// TrustHooks records the exact hashes reviewed by the user.
func TrustHooks(client *Client, hooks []Hook) error {
	edits := make([]any, 0, len(hooks))
	for _, hook := range hooks {
		edits = append(edits, map[string]any{"keyPath": toml.Key{"hooks", "state", hook.Key, "trusted_hash"}.String(), "value": hook.CurrentHash, "mergeStrategy": "replace"})
	}
	return client.Call("config/batchWrite", map[string]any{"edits": edits}, nil)
}
