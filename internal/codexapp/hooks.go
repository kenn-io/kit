package codexapp

import (
	"context"
	"encoding/json/jsontext"
	"errors"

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

// ErrHooksUnreported means Codex did not report the requested workspace.
var ErrHooksUnreported = errors.New("the Codex app server didn't report hooks for this folder")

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
		return nil, nil, ErrHooksUnreported
	}
	return listed.Data[0].Hooks, listed.Data[0].Errors, nil
}

type hookReportKey struct{}

type executableKey struct{}

// WithExecutable selects the Codex executable for this operation.
func WithExecutable(ctx context.Context, path string) context.Context {
	return context.WithValue(ctx, executableKey{}, path)
}

// Executable returns the selected executable or the default on PATH.
func Executable(ctx context.Context) string {
	if path, ok := ctx.Value(executableKey{}).(string); ok && path != "" {
		return path
	}
	return "codex"
}

// WithHookReport attaches a callback for hooks matched by a check.
func WithHookReport(ctx context.Context, report func(string, []Hook)) context.Context {
	return context.WithValue(ctx, hookReportKey{}, report)
}

// ReportHooks delivers matched hooks when the caller requested them.
func ReportHooks(ctx context.Context, cwd string, hooks []Hook) {
	if report, ok := ctx.Value(hookReportKey{}).(func(string, []Hook)); ok {
		report(cwd, hooks)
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
