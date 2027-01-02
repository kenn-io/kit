package agentsetup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"

	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentmcp"
)

// Hooks installs and checks one hook registration.
func Hooks(agent string, opts agenthook.InstallOptions) Item {
	a := agenthook.Agent(agent)
	_, known := agenthook.LookupProfile(a)
	item := Item{Name: "hooks", workspaceDir: opts.WorkspaceDir, retrySetup: true, Check: func(ctx context.Context) (Status, error) {
		if !known {
			return Status{State: StateUnknown, Reason: "Hook inspection is unavailable for " + agent, NextStep: "Inspect hooks in " + agent}, nil
		}
		r, err := agenthook.Check(ctx, a, opts)
		if err != nil {
			return Status{}, err
		}
		status := Status{State: State(r.State), Reason: r.Reason, NextStep: r.NextStep, ConfigPath: r.ConfigPath, HookCount: r.HookCount}
		if status.State == StateForeign {
			status.NextStep = thenSetup(ctx, hookForeignStep(opts.Marker, r.ConfigPath))
		} else if a == agenthook.AgentOpenCode && strings.Contains(status.NextStep, "@opencode/cli") {
			status.NextStep = thenSetup(ctx, status.NextStep)
		}
		return status, nil
	}}
	if known {
		item.Install = func(ctx context.Context) error {
			opts := opts
			opts.ReplaceForeign = opts.ReplaceForeign || ctx.Value(replaceForeignKey{}) != nil
			res, err := agenthook.InstallContext(ctx, a, opts)
			if errors.Is(err, agenthook.ErrForeignHook) && len(res.Foreign) > 0 {
				return &foreignRefusalError{fmt.Errorf("%w: %s", err, formatForeignHooks(res.Foreign)), hookForeignStep(opts.Marker, res.ConfigPath)}
			}
			return err
		}
	}
	return item
}

// foreignRefusalError is an install refused because of entries the application
// did not write. Step says how to clear them, naming the refused config.
type foreignRefusalError struct {
	err  error
	step string
}

func (e *foreignRefusalError) Error() string { return e.err.Error() }
func (e *foreignRefusalError) Unwrap() error { return e.err }

// thenSetup appends the rerun of Run's setup command to a foreign next step.
func thenSetup(ctx context.Context, step string) string {
	if command, _ := ctx.Value(setupCommandKey{}).(string); command != "" {
		return step + ", then run " + command
	}
	return step
}

func hookForeignStep(marker, path string) string {
	return fmt.Sprintf("Remove these hooks%s, or edit each command so it no longer contains %q", inConfig(" from ", path), strings.TrimSpace(marker))
}

func mcpForeignStep(name, path string) string {
	return fmt.Sprintf("Remove or rename the MCP server %q%s", name, inConfig(" in ", path))
}

func inConfig(prep, path string) string {
	if path == "" {
		return ""
	}
	return prep + homePath(path)
}

func formatForeignHooks(foreign []agenthook.ForeignHook) string {
	hooks := make([]string, len(foreign))
	for i, hook := range foreign {
		hooks[i] = hook.String()
	}
	return strings.Join(hooks, ", ")
}

func formatForeignDetail(detail, manager string) string {
	if manager != "" {
		return detail + " (managed by " + manager + ")"
	}
	return detail
}

// MCP installs and checks a named MCP server.
func MCP(agent, name string, server agentmcp.Server) Item {
	a := agentmcp.Agent(agent)
	_, known := agentmcp.LookupProfile(a)
	item := Item{Name: "mcp " + name, retrySetup: true, noHooks: true, Check: func(ctx context.Context) (Status, error) {
		if !known {
			return Status{State: StateUnknown, Reason: "MCP inspection is unavailable for " + agent, NextStep: "Inspect the server in " + agent}, nil
		}
		r, err := agentmcp.Check(ctx, a, name, server)
		if err != nil {
			return Status{}, err
		}
		status := Status{State: State(r.State), Reason: r.Reason, NextStep: r.NextStep, ConfigPath: r.ConfigPath}
		if status.State == StateForeign {
			status.NextStep = thenSetup(ctx, mcpForeignStep(name, r.ConfigPath))
		}
		if a == agentmcp.AgentCodex && r.State == agentmcp.CheckOK {
			status.ToolCount = new(r.ToolCount)
		}
		return status, nil
	}}
	if known {
		item.Install = func(ctx context.Context) error {
			res, err := agentmcp.Install(a, agentmcp.InstallOptions{Name: name, Server: server, ReplaceForeign: ctx.Value(replaceForeignKey{}) != nil})
			if errors.Is(err, agentmcp.ErrForeignServer) && res.Foreign != nil {
				detail := formatForeignDetail(fmt.Sprintf("%q", res.Foreign.Name), res.Foreign.ManagedBy)
				return &foreignRefusalError{fmt.Errorf("%w: %s", err, detail), mcpForeignStep(name, res.ConfigPath)}
			}
			return err
		}
	}
	item.Commands = func() (agenthook.Commands, error) {
		if !known {
			return agenthook.Commands{}, fmt.Errorf("%w for agent %q", agentmcp.ErrCommandUnavailable, agent)
		}
		return agentmcp.Command(a, name, server)
	}
	return item
}

// Print writes manual MCP commands without installing or checking items.
func Print(w io.Writer, opts Options) error {
	if len(opts.Agents) == 0 {
		opts.Agents = detectedAgents("claude", "codex")
		if len(opts.Agents) == 0 {
			opts.Agents = []string{"claude", "codex"}
		}
	}
	entries, err := resolve(opts)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.item.Commands == nil {
			continue
		}
		commands, err := e.item.Commands()
		if errors.Is(err, agentmcp.ErrCommandUnavailable) {
			// Each unavailable-command error already names its agent.
			if _, err := fmt.Fprintf(w, "# %s\n", err); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		command := commands.POSIX
		if runtime.GOOS == "windows" {
			command = commands.PowerShell
		}
		if _, err := fmt.Fprintln(w, command); err != nil {
			return err
		}
	}
	return nil
}
