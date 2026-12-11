package agentsetup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentmcp"
	"go.kenn.io/kit/internal/codexapp/testserver"
)

func execute(ctx context.Context, opts Options, args ...string) (string, error) {
	var out bytes.Buffer
	root := &cobra.Command{Use: "app", SilenceErrors: true, SilenceUsage: true}
	root.SetOut(&out)
	root.AddCommand(NewCommand(opts))
	root.SetArgs(append([]string{"setup"}, args...))
	err := root.ExecuteContext(ctx)
	return out.String(), err
}

func TestSetupDetectsAgy(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("PATH", t.TempDir())
	executable := testserver.InstallExecutable(t, "agy")
	opts := Options{Items: func(agent string) ([]Item, error) {
		return []Item{Hooks(agent, agenthook.InstallOptions{
			Executable: executable,
			Arguments:  []string{"example-hook"},
			Marker:     "example-hook",
			Hooks:      []agenthook.Hook{{Event: agenthook.EventStop}},
		})}, nil
	}}
	out, err := execute(t.Context(), opts)
	require.NoError(t, err)
	require.Contains(t, out, "1 hook in ~/.gemini/config/hooks.json")
}

func TestCommandCheckAndPrint(t *testing.T) {
	installed := false
	opts := Options{Items: func(agent string) ([]Item, error) {
		return []Item{{Name: "custom", Install: func(context.Context) error { installed = true; return nil }, Check: func(context.Context) (Status, error) { return Status{State: StateMissing}, nil }}, MCP(agent, "example", agentmcp.Server{Command: "example"})}, nil
	}}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	text, err := execute(t.Context(), opts, "--agent", "claude", "--check")
	require.ErrorIs(t, err, ErrNotReady)
	require.False(t, installed)
	require.Contains(t, text, "app setup --agent claude")
	output, err := execute(t.Context(), opts, "--print", "--agent", "codex")
	require.NoError(t, err)
	if runtime.GOOS == "windows" {
		require.Contains(t, output, "'codex' 'mcp' 'add'")
	} else {
		require.Contains(t, output, "codex mcp add")
	}
	require.False(t, installed)
}

func TestCommandReportsCancellation(t *testing.T) {
	for _, args := range [][]string{{"--agent", "codex"}, {"--agent", "codex", "--json"}} {
		ctx, cancel := context.WithCancel(t.Context())
		out, err := execute(ctx, Options{Items: func(string) ([]Item, error) {
			return []Item{{Name: "interrupted", Check: func(context.Context) (Status, error) { cancel(); return Status{State: StateOK}, nil }}}, nil
		}}, args...)
		require.ErrorIs(t, err, context.Canceled)
		require.Contains(t, out, "interrupted")
		require.Contains(t, out, "unknown")
		cancel()
	}
}

func TestCommandCancellationWithNoItems(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out, err := execute(ctx, Options{Items: func(string) ([]Item, error) {
		cancel()
		return nil, nil
	}}, "--agent", "codex")
	require.ErrorIs(t, err, context.Canceled)
	require.Empty(t, out)
}

func TestCommandRepairGuidance(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CODEX_HOME", t.TempDir())
	opts := Options{RepairCommand: "app agent-hook install", Items: func(agent string) ([]Item, error) {
		return []Item{MCP(agent, "example", agentmcp.Server{Command: "example"})}, nil
	}}
	out, err := execute(t.Context(), opts, "--agent", "codex", "--check")
	require.ErrorIs(t, err, ErrNotReady)
	require.Contains(t, out, "app agent-hook install")
}

func TestCommandCheckFooter(t *testing.T) {
	opts := Options{Items: func(string) ([]Item, error) {
		return []Item{{Name: "custom", Check: func(context.Context) (Status, error) {
			return Status{State: StateMissing}, nil
		}}}, nil
	}}
	out, err := execute(t.Context(), opts, "--agent", "codex", "--check")
	require.ErrorIs(t, err, ErrNotReady)
	require.Contains(t, out, "Attention needed for 1 step.")
	require.NotContains(t, out, "afterwards")

	out, err = execute(t.Context(), opts, "--agent", "codex")
	require.ErrorIs(t, err, ErrNotReady)
	require.Contains(t, out, "app setup --agent codex --check")
}

func TestSetupReplacesForeignHooks(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("HOME", workspace)
	t.Setenv("USERPROFILE", workspace)
	t.Chdir(workspace)
	executable, err := os.Executable()
	require.NoError(t, err)
	path := filepath.Join(config, "settings.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"example example-hook","_managedBy":"skillshare:example"}]}]}}`), 0o600))
	wrapped := 0
	var wrappedErrs []error
	opts := Options{Items: func(agent string) ([]Item, error) {
		item := Hooks(agent, agenthook.InstallOptions{
			Executable: executable,
			Arguments:  []string{"example-hook"},
			Marker:     "example-hook",
			Hooks:      []agenthook.Hook{{Event: agenthook.EventStop}},
		})
		// A caller's wrapper runs, with or without --replace, and sees ErrForeignHook on refusal.
		install := item.Install
		item.Install = func(ctx context.Context) error {
			wrapped++
			err := install(ctx)
			wrappedErrs = append(wrappedErrs, err)
			return err
		}
		return []Item{item}, nil
	}}

	out, err := execute(t.Context(), opts, "--agent", "claude")
	require.ErrorIs(t, err, ErrNotReady)
	require.Contains(t, out, "needs you")
	require.Contains(t, out, "app setup --agent claude --replace-only claude:hooks")
	require.Len(t, wrappedErrs, 1)
	require.ErrorIs(t, wrappedErrs[0], agenthook.ErrForeignHook)

	out, err = execute(t.Context(), opts, "--agent", "claude", "--replace")
	require.NoError(t, err, out)
	require.Contains(t, out, "1 hook in")
	require.Equal(t, 2, wrapped)
	require.Len(t, wrappedErrs, 2)
	require.NoError(t, wrappedErrs[1])
}

func TestSetupReportsForeignWhenCheckCannotInspectExplicitPath(t *testing.T) {
	config, alternate, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("HOME", workspace)
	t.Setenv("USERPROFILE", workspace)
	t.Chdir(workspace)
	executable, err := os.Executable()
	require.NoError(t, err)
	altPath := filepath.Join(alternate, "settings.json")
	require.NoError(t, os.WriteFile(altPath, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"example example-hook","_managedBy":"skillshare:example"}]}]}}`), 0o600))
	opts := Options{
		Agents:       []string{"claude"},
		SetupCommand: "app setup",
		Items: func(agent string) ([]Item, error) {
			return []Item{Hooks(agent, agenthook.InstallOptions{
				ConfigPath: altPath,
				Executable: executable,
				Arguments:  []string{"example-hook"},
				Marker:     "example-hook",
				Hooks:      []agenthook.Hook{{Event: agenthook.EventStop}},
			})}, nil
		},
	}

	// CheckOnly and mutating Run both report StateForeign with a foreign-hook
	// explanation rather than an unrelated "outside the active user config" reason.
	checkOpts := opts
	checkOpts.CheckOnly = true
	checkReport, err := Run(t.Context(), checkOpts)
	require.NoError(t, err)
	require.Len(t, checkReport.Rows, 1)
	require.Equal(t, StateForeign, checkReport.Rows[0].State)
	require.Contains(t, checkReport.Rows[0].Reason, "skillshare")
	require.NotContains(t, checkReport.Rows[0].Reason, "outside the active user config")

	report, err := Run(t.Context(), opts)
	require.NoError(t, err)
	require.Len(t, report.Rows, 1)
	require.Equal(t, StateForeign, report.Rows[0].State)
	require.Contains(t, report.Rows[0].Reason, "skillshare")
	require.NotContains(t, report.Rows[0].Reason, "outside the active user config")
	require.Contains(t, report.Rows[0].NextStep, "--replace-only claude:hooks")

	// Even when a custom item's Check returns StateUnknown with a non-empty
	// reason, Run overwrites Reason with the foreign-hook error from Install.
	customOpts := Options{
		Agents:       []string{"claude"},
		SetupCommand: "app setup",
		Items: func(agent string) ([]Item, error) {
			item := Hooks(agent, agenthook.InstallOptions{
				ConfigPath: altPath,
				Executable: executable,
				Arguments:  []string{"example-hook"},
				Marker:     "example-hook",
				Hooks:      []agenthook.Hook{{Event: agenthook.EventStop}},
			})
			item.Check = func(context.Context) (Status, error) {
				return Status{State: StateUnknown, Reason: "stale unknown reason"}, nil
			}
			return []Item{item}, nil
		},
	}
	customReport, err := Run(t.Context(), customOpts)
	require.NoError(t, err)
	require.Len(t, customReport.Rows, 1)
	require.Equal(t, StateForeign, customReport.Rows[0].State)
	require.Contains(t, customReport.Rows[0].Reason, "skillshare")
	require.NotContains(t, customReport.Rows[0].Reason, "stale unknown reason")
}

func TestSetupReplacesForeignMCP(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	path := filepath.Join(dir, ".claude.json")
	original := []byte(`{"mcpServers":{"example":{"command":"other","_managedBy":"manager:example"}}}`)
	require.NoError(t, os.WriteFile(path, original, 0o600))
	opts := Options{Items: func(agent string) ([]Item, error) {
		return []Item{MCP(agent, "example", agentmcp.Server{Command: "example"})}, nil
	}}
	for _, args := range [][]string{{"--agent", "claude"}, {"--agent", "claude", "--check"}} {
		out, err := execute(t.Context(), opts, args...)
		require.ErrorIs(t, err, ErrNotReady)
		require.Contains(t, out, "needs you")
		require.Contains(t, out, "manager")
		require.Contains(t, out, "app setup --agent claude --replace-only")
		require.Contains(t, out, "claude:mcp example")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, original, data)
	}
	// Claude is not on PATH, so readiness stays unknown after the takeover.
	out, err := execute(t.Context(), opts, "--agent", "claude", "--replace")
	require.ErrorIs(t, err, ErrNotReady)
	require.NotContains(t, out, "needs you")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(data), `"command": "example"`)
	require.NotContains(t, string(data), "_managedBy")
	require.NotContains(t, string(data), `"other"`)
}

func TestSetupReplacesOnlyTheSelectedRegistration(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("GEMINI_CLI_HOME", "")
	t.Setenv("PATH", t.TempDir())
	t.Chdir(home)
	executable, err := os.Executable()
	require.NoError(t, err)
	foreignHook := func(marker string) []byte {
		return []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"example ` + marker + `","_managedBy":"skillshare:example"}]}]}}`)
	}
	foreignMCP := []byte(`{"mcpServers":{"example":{"command":"other","_managedBy":"manager:example"}}}`)
	hookPaths := []string{filepath.Join(home, "one", "settings.json"), filepath.Join(home, "two", "settings.json")}
	var mcpPaths []string
	for i, path := range hookPaths {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, foreignHook(fmt.Sprintf("hook-%d", i)), 0o600))
	}
	for _, agent := range []agentmcp.Agent{agentmcp.AgentClaude, agentmcp.AgentGemini} {
		path, err := agentmcp.ConfigPath(agent)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, foreignMCP, 0o600))
		mcpPaths = append(mcpPaths, path)
	}
	opts := Options{SetupCommand: "app setup", Agents: []string{"claude", "gemini"}, Items: func(agent string) ([]Item, error) {
		items := []Item{MCP(agent, "example", agentmcp.Server{Command: "example"})}
		if agent == "claude" {
			for i, path := range hookPaths {
				marker := fmt.Sprintf("hook-%d", i)
				items = append(items, Hooks(agent, agenthook.InstallOptions{
					ConfigPath: path,
					Executable: executable,
					Arguments:  []string{marker},
					Marker:     marker,
					Hooks:      []agenthook.Hook{{Event: agenthook.EventStop}},
				}))
			}
		}
		return items, nil
	}}
	report, err := Run(t.Context(), opts)
	require.NoError(t, err)
	var steps []string
	for _, row := range report.Rows {
		require.Equal(t, StateForeign, row.State, row.Piece)
		steps = append(steps, row.NextStep)
	}
	require.Equal(t, []string{
		opts.replaceCommand("claude:mcp example"),
		opts.replaceCommand("claude:hooks"),
		opts.replaceCommand("claude:hooks#2"),
		opts.replaceCommand("gemini:mcp example"),
	}, steps)

	opts.ReplaceOnly = []string{"claude:mcp example", "claude:hooks#2"}
	_, err = Run(t.Context(), opts)
	require.NoError(t, err)
	for i, path := range append(mcpPaths, hookPaths...) {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		// Only Claude's server (0) and the second hook registration (3) change.
		if i == 0 || i == 3 {
			assert.NotContains(t, string(data), "_managedBy", path)
		} else {
			assert.Contains(t, string(data), "_managedBy", path)
		}
	}
}

func TestSetupNamesTheItemThatRefused(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	path, err := agentmcp.ConfigPath(agentmcp.AgentClaude)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{"two":{"command":"other"},"three":{"command":"other"}}}`), 0o600))
	ok := func(context.Context) (Status, error) { return Status{State: StateOK}, nil }
	opts := Options{Agents: []string{"claude"}, SetupCommand: "app setup", Items: func(agent string) ([]Item, error) {
		one := MCP(agent, "one", agentmcp.Server{Command: "one"})
		two := MCP(agent, "two", agentmcp.Server{Command: "two"})
		three := MCP(agent, "three", agentmcp.Server{Command: "three"})
		// A caller's wrapper also installs two, so it returns two's refusal.
		install := one.Install
		one.Install = func(ctx context.Context) error {
			if err := install(ctx); err != nil {
				return err
			}
			return two.Install(ctx)
		}
		one.Check = ok
		custom := Item{Name: "custom", Check: ok, Install: func(context.Context) error {
			return fmt.Errorf("custom: %w", agentmcp.ErrForeignServer)
		}}
		return []Item{one, two, three, custom}, nil
	}}
	report, err := Run(t.Context(), opts)
	require.NoError(t, err)
	var steps []string
	for _, row := range report.Rows {
		require.Equal(t, StateForeign, row.State, row.Piece)
		steps = append(steps, row.NextStep)
	}
	require.Equal(t, []string{
		opts.replaceCommand("claude:mcp two"),
		opts.replaceCommand("claude:mcp two"),
		opts.replaceCommand("claude:mcp three"),
		"Remove or rename the conflicting entry, then run app setup --agent claude",
	}, steps)

	opts.ReplaceOnly = []string{"claude:mcp two"}
	_, err = Run(t.Context(), opts)
	require.NoError(t, err)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"command": "two"`)
	assert.NotContains(t, string(data), `"command": "three"`)
}

func TestSetupQuotesSuggestedItemForTheShell(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PATH", os.Getenv("PATH"))
	path, err := agentmcp.ConfigPath(agentmcp.AgentClaude)
	require.NoError(t, err)
	name := `ex'ample$HOME`
	require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{"ex'ample$HOME":{"command":"other"}}}`), 0o600))
	shell, setup := []string{"sh", "-c"}, "printf '%s\\n'"
	if runtime.GOOS == "windows" {
		shell, setup = []string{"powershell", "-NoProfile", "-Command"}, "& { $args }"
	}
	report, err := Run(t.Context(), Options{Agents: []string{"claude"}, SetupCommand: setup, Items: func(agent string) ([]Item, error) {
		return []Item{MCP(agent, name, agentmcp.Server{Command: "example"})}, nil
	}})
	require.NoError(t, err)
	require.Len(t, report.Rows, 1)
	out, err := exec.CommandContext(t.Context(), shell[0], append(shell[1:], report.Rows[0].NextStep)...).Output()
	require.NoError(t, err, report.Rows[0].NextStep)
	args := strings.Fields(strings.ReplaceAll(string(out), "\r", ""))
	require.Equal(t, []string{"--agent", "claude", "--replace-only", "claude:mcp", name}, args)
}
