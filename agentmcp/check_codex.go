package agentmcp

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"

	"go.kenn.io/kit/internal/codexapp"
)

type codexConfig struct {
	Servers map[string]struct {
		StartupReadiness string `toml:"startup_readiness"`
		Enabled          *bool  `toml:"enabled"`
	} `toml:"mcp_servers"`
}

func checkCodex(ctx context.Context, name string, config codexConfig, result CheckResult) CheckResult {
	executable := codexapp.Executable(ctx)
	client, err := codexapp.Start(ctx, executable, "", codexapp.DefaultLimit)
	if err != nil {
		result = checkProbeError(err, result)
		switch {
		case executable == "codex":
		case errors.Is(err, fs.ErrPermission):
			result.NextStep = fmt.Sprintf("Make the Codex executable %q executable", executable)
		case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
			result.NextStep = fmt.Sprintf("Correct the Codex executable path %q", executable)
		}
		return result
	}
	defer client.Close()
	var listed struct {
		Data []struct {
			Name       string                    `json:"name"`
			Tools      map[string]jsontext.Value `json:"tools"`
			ToolsError *string                   `json:"toolsError"`
		} `json:"data"`
	}
	thread, err := startCodexThread(client, name)
	if errors.Is(err, errServerOverride) {
		result.Reason = errServerOverride.Error()
		return result
	}
	if err != nil {
		return checkProbeError(err, result)
	}
	if err := client.Call("mcpServerStatus/list", map[string]any{"serverName": name, "threadId": thread}, &listed); err != nil {
		return checkProbeError(err, result)
	}
	for _, server := range listed.Data {
		if server.Name != name {
			continue
		}
		switch {
		case server.ToolsError != nil:
			result.State, result.Reason, result.NextStep = CheckFailed, *server.ToolsError, "Correct the server error and retry"
		case server.Tools == nil || config.Servers[name].StartupReadiness == "catalog":
			result.Reason = "Codex couldn't confirm the server's tools are current"
		default:
			result.State, result.Reason, result.NextStep, result.ToolCount = CheckOK, "Codex returned the server's tools", "", len(server.Tools)
		}
		return result
	}
	result.Reason = "Codex didn't report this MCP server"
	return result
}

var errServerOverride = errors.New("another Codex config, such as the project's, changes this MCP server")

// startCodexThread opens a session that Codex does not save. Without one, Codex
// starts the server in its own home folder, where a server that needs a project
// fails. A session also runs hooks and starts every server of the configs and
// plugins, so everything but the checked server is turned off. That
// server is made optional, because Codex reports no status for a session that
// a required server stopped.
func startCodexThread(client *codexapp.Client, name string) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	var effective struct {
		Config struct {
			Servers map[string]jsontext.Value `json:"mcp_servers"`
		} `json:"config"`
		Layers []struct {
			Name struct {
				Type string `json:"type"`
			} `json:"name"`
			Config struct {
				Servers map[string]jsontext.Value `json:"mcp_servers"`
			} `json:"config"`
			DisabledReason string `json:"disabledReason"`
		} `json:"layers"`
	}
	if err := client.Call("config/read", map[string]any{"cwd": cwd, "includeLayers": true}, &effective); err != nil {
		return "", err
	}
	for _, layer := range effective.Layers {
		if _, ok := layer.Config.Servers[name]; ok && layer.Name.Type != "user" && layer.DisabledReason == "" {
			return "", errServerOverride
		}
	}
	servers := map[string]any{name: map[string]any{"required": false}}
	for other := range effective.Config.Servers {
		if other != name {
			servers[other] = map[string]any{"enabled": false}
		}
	}
	var started struct {
		Thread struct {
			ID string `json:"id"`
		} `json:"thread"`
	}
	err = client.Call("thread/start", map[string]any{
		"cwd": cwd, "ephemeral": true,
		"config": map[string]any{"features": map[string]any{"hooks": false, "plugins": false}, "mcp_servers": servers},
	}, &started)
	if err == nil && started.Thread.ID == "" {
		err = errors.New("codex thread/start: missing thread ID")
	}
	return started.Thread.ID, err
}
