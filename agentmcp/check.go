package agentmcp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"

	"github.com/BurntSushi/toml"
)

// CheckState describes the native agent's view of one MCP registration.
type CheckState string

const (
	CheckOK       CheckState = "ok"
	CheckMissing  CheckState = "missing"
	CheckOutdated CheckState = "outdated"
	CheckFailed   CheckState = "failed"
	CheckUnknown  CheckState = "unknown"
	// CheckForeign is a same-named server the application did not write.
	CheckForeign CheckState = "foreign"
)

// CheckResult contains native status and an actionable next step.
// ToolCount is populated for Codex when State is CheckOK.
type CheckResult struct {
	Agent      Agent
	ConfigPath string
	State      CheckState
	Reason     string
	NextStep   string
	ToolCount  int
}

// Check inspects active user config and asks Claude or Codex about one server.
// It writes no config or ownership record, but the agent may launch the
// configured server and update its own runtime state. A same-named server the
// application did not write returns CheckForeign for every agent before any
// probe. An unsupported native check or an inconclusive probe returns
// CheckUnknown.
func Check(ctx context.Context, agent Agent, name string, server Server) (CheckResult, error) {
	entry, err := prepareConfig(agent, name, server)
	if err != nil {
		return CheckResult{}, err
	}
	path, err := ConfigPath(agent)
	if err != nil {
		return CheckResult{}, err
	}
	result := CheckResult{Agent: agent, ConfigPath: path, State: CheckUnknown, NextStep: "Inspect the server in the agent"}
	original, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	var p plan
	var foreign *ForeignServer
	if err == nil {
		p, err = planConfig(agent, original, name, entry, server.PreviousBearerTokenEnvVar, false, true)
	}
	if err == nil {
		var records map[string][]string
		if _, records, err = loadOwnership(path); err == nil {
			record, recorded := records[name]
			_, foreign, err = classify(agent, name, p, record, recorded, registrations(agent, server, entry))
		}
	}
	var config codexConfig
	if err == nil && foreign == nil && agent == AgentCodex && p.present {
		_, err = toml.Decode(string(original), &config)
	}
	switch {
	case err != nil:
		result.Reason, result.NextStep = err.Error(), "Correct the agent MCP config"
	case foreign != nil:
		result.State = CheckForeign
		result.Reason = fmt.Sprintf("The MCP server %q is not recorded as written by this application", name)
		if foreign.ManagedBy != "" {
			result.Reason += " (managed by " + foreign.ManagedBy + ")"
		}
		result.NextStep = "Remove it, or reinstall with --replace to take it over"
	case agent != AgentClaude && agent != AgentCodex:
		result.Reason = "This check can't verify MCP servers in this agent"
	case !p.present:
		result.State, result.Reason, result.NextStep = CheckMissing, "The named MCP server is missing", "Install the application's MCP server"
	case agent == AgentCodex && config.Servers[name].Enabled != nil && !*config.Servers[name].Enabled:
		result.State, result.Reason, result.NextStep = CheckFailed, "The MCP server is disabled", fmt.Sprintf("Set `enabled = true` for `mcp_servers.%s` in Codex's config.toml", name)
	case p.changed:
		result.State, result.Reason, result.NextStep = CheckOutdated, "The MCP server settings don't match this application's setup", "Reinstall the application's MCP server"
	case agent == AgentCodex:
		result = checkCodex(ctx, name, config, result)
	default:
		result = checkClaude(ctx, name, result)
	}
	return result, nil
}

func selectedExecutableStep(err error, executable string) string {
	if executable == "" || executable == "codex" {
		return ""
	}
	switch {
	case errors.Is(err, fs.ErrPermission):
		return fmt.Sprintf("Make the Codex executable %q executable", executable)
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, fs.ErrNotExist):
		return fmt.Sprintf("Correct the Codex executable path %q", executable)
	}
	return ""
}

func checkProbeError(err error, result CheckResult, executable string) CheckResult {
	result.Reason = err.Error()
	if step := selectedExecutableStep(err, executable); step != "" {
		result.NextStep = step
	} else if errors.Is(err, exec.ErrNotFound) {
		profile, _ := LookupProfile(result.Agent)
		result.NextStep = "Install " + profile.DisplayName + " and make it available on PATH"
	} else if errors.Is(err, context.DeadlineExceeded) {
		result.Reason += "; server startup may need longer"
		result.NextStep = "Retry once the server is ready"
	}
	return result
}
