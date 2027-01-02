package agentmcp

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"go.kenn.io/kit/agenthook"
)

// ErrCommandUnavailable indicates that no manual command can express the registration.
var ErrCommandUnavailable = errors.New("manual MCP command unavailable")

// Command renders a manual user registration for POSIX shells and PowerShell.
// Commands can contain credentials and must be handled like config files.
// Codex's CLI cannot express literal HTTP headers or forward variables by
// name, so Command returns ErrCommandUnavailable for non-empty Headers, or when a
// variable listed in EnvVars is set, even to an empty value.
func Command(agent Agent, name string, server Server) (agenthook.Commands, error) {
	entry, err := prepareConfig(agent, name, server)
	if errors.Is(err, errInvalidCodexServerName) {
		return agenthook.Commands{}, fmt.Errorf("%s mcp add rejects server name %q: %w", agent, name, ErrCommandUnavailable)
	}
	if err != nil {
		return agenthook.Commands{}, err
	}
	if agent != AgentClaude && agent != AgentCodex {
		return agenthook.Commands{}, fmt.Errorf("%w for agent %q", ErrCommandUnavailable, agent)
	}
	allowed := "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-"
	if agent == AgentCodex {
		allowed += ":@/."
		if i := slices.IndexFunc(server.EnvVars, envSet); i >= 0 {
			return agenthook.Commands{}, fmt.Errorf("codex mcp add cannot forward %s by name: %w", server.EnvVars[i], ErrCommandUnavailable)
		}
	}
	if strings.ContainsFunc(name, func(r rune) bool { return !strings.ContainsRune(allowed, r) }) {
		return agenthook.Commands{}, fmt.Errorf("%s mcp add rejects server name %q: %w", agent, name, ErrCommandUnavailable)
	}
	args := []string{"mcp", "add"}
	if agent == AgentClaude {
		args = append(args, "--scope", "user")
	}
	switch {
	case server.URL != "" && agent == AgentCodex:
		if len(server.Headers) != 0 {
			return agenthook.Commands{}, fmt.Errorf("codex mcp add cannot express literal HTTP headers: %w", ErrCommandUnavailable)
		}
		args = append(args, "--url", server.URL)
		if server.BearerTokenEnvVar != "" {
			args = append(args, "--bearer-token-env-var", server.BearerTokenEnvVar)
		}
		args = append(args, "--", name)
	case server.URL != "":
		args = append(args, "--transport", entry["type"].(string))
		headers, _ := entry["headers"].(map[string]string)
		for _, key := range slices.Sorted(maps.Keys(headers)) {
			args = append(args, "--header", key+": "+headers[key])
		}
		args = append(args, "--", name, server.URL)
	default:
		for _, key := range slices.Sorted(maps.Keys(server.Env)) {
			args = append(args, "--env", key+"="+server.Env[key])
		}
		args = append(args, "--", name, server.Command)
		args = append(args, server.Args...)
	}
	return agenthook.BuildCommand(string(agent), args...)
}

func envSet(name string) bool {
	_, ok := os.LookupEnv(name)
	return ok
}
