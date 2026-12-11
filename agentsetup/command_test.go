package agentsetup

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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
	require.Contains(t, out, `Remove these hooks from `+path+`, or edit each command so it no longer contains "example-hook", then run app setup --agent claude`)
	require.NotContains(t, out, "--replace")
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
	require.Equal(t, hookStep(altPath), checkReport.Rows[0].NextStep)

	report, err := Run(t.Context(), opts)
	require.NoError(t, err)
	require.Len(t, report.Rows, 1)
	require.Equal(t, StateForeign, report.Rows[0].State)
	require.Contains(t, report.Rows[0].Reason, "skillshare")
	require.NotContains(t, report.Rows[0].Reason, "outside the active user config")
	require.Equal(t, hookStep(altPath), report.Rows[0].NextStep)
	require.Equal(t, altPath, report.Rows[0].ConfigPath)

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
		require.Contains(t, out, `Remove or rename the MCP server "example" in `+path+`, then run app setup --agent claude`)
		require.NotContains(t, out, "--replace")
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

func TestSetupForeignAdviceDoesNotReplaceOtherAgents(t *testing.T) {
	claude, gemini := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("GEMINI_CLI_HOME", gemini)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	claudePath := filepath.Join(claude, ".claude.json")
	geminiPath := filepath.Join(gemini, ".gemini", "settings.json")
	require.NoError(t, os.MkdirAll(filepath.Dir(geminiPath), 0o700))
	original := []byte(`{"mcpServers":{"example":{"command":"other","_managedBy":"manager:example"}}}`)
	require.NoError(t, os.WriteFile(claudePath, original, 0o600))
	require.NoError(t, os.WriteFile(geminiPath, original, 0o600))
	report, err := Run(t.Context(), Options{
		Agents:       []string{"claude", "gemini"},
		SetupCommand: "app setup",
		Items: func(agent string) ([]Item, error) {
			return []Item{MCP(agent, "example", agentmcp.Server{Command: "example"})}, nil
		},
	})
	require.NoError(t, err)
	require.Len(t, report.Rows, 2)
	for _, row := range report.Rows {
		assert.Equal(t, StateForeign, row.State, row.Agent)
		assert.NotContains(t, row.NextStep, "--replace", row.Agent)
	}
	for _, path := range []string{claudePath, geminiPath} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, original, data, path)
	}
}

func TestSetupForeignHookAdviceKeepsOtherItemsInstalling(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("HOME", workspace)
	t.Setenv("USERPROFILE", workspace)
	t.Chdir(workspace)
	executable, err := os.Executable()
	require.NoError(t, err)
	path := filepath.Join(config, "settings.json")
	foreign := `{"type":"command","command":"example example-hook","_managedBy":"skillshare:example"}`
	require.NoError(t, os.WriteFile(path, []byte(`{"hooks":{"Stop":[{"hooks":[`+foreign+`]}]}}`), 0o600))
	report, err := Run(t.Context(), Options{
		Agents:       []string{"claude"},
		SetupCommand: "app setup",
		Items: func(agent string) ([]Item, error) {
			hooks := Hooks(agent, agenthook.InstallOptions{
				Executable: executable,
				Arguments:  []string{"example-hook"},
				Marker:     "example-hook",
				Hooks:      []agenthook.Hook{{Event: agenthook.EventStop}},
			})
			other := Hooks(agent, agenthook.InstallOptions{
				Executable: executable,
				Arguments:  []string{"other-hook"},
				Marker:     "other-hook",
				Hooks:      []agenthook.Hook{{Event: agenthook.EventSessionStart}},
			})
			other.Name = "other hooks"
			return []Item{hooks, other}, nil
		},
	})
	require.NoError(t, err)
	require.Len(t, report.Rows, 2)
	assert.Equal(t, StateForeign, report.Rows[0].State)
	assert.Equal(t, hookStep(path), report.Rows[0].NextStep)
	assert.Equal(t, StateOK, report.Rows[1].State, report.Rows[1].Reason)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Contains(t, string(data), "skillshare:example")
	assert.Contains(t, string(data), "other-hook")
}

func TestSetupCheckOnlyForeignItemDropsReplaceAdvice(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".claude.json"), []byte(`{"mcpServers":{"example":{"command":"other","_managedBy":"manager:example"}}}`), 0o600))
	report, err := Run(t.Context(), Options{
		Agents:       []string{"claude"},
		SetupCommand: "app setup",
		Items: func(agent string) ([]Item, error) {
			item := MCP(agent, "example", agentmcp.Server{Command: "example"})
			item.Install = nil
			return []Item{item}, nil
		},
	})
	require.NoError(t, err)
	require.Len(t, report.Rows, 1)
	assert.Equal(t, StateForeign, report.Rows[0].State)
	assert.Equal(t, `Remove or rename the MCP server "example" in `+filepath.Join(dir, ".claude.json")+`, then run app setup --agent claude`, report.Rows[0].NextStep)
}

func hookStep(path string) string {
	return `Remove these hooks from ` + homePath(path) + `, or edit each command so it no longer contains "example-hook", then run app setup --agent claude`
}

func TestSetupForeignHookAdviceNamesPathAndMatchers(t *testing.T) {
	config, alternate, workspace := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("HOME", workspace)
	t.Setenv("USERPROFILE", workspace)
	t.Chdir(workspace)
	executable, err := os.Executable()
	require.NoError(t, err)
	altPath := filepath.Join(alternate, "settings.json")
	foreign := `{"type":"command","command":"example example-hook"}`
	original := `{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[` + foreign + `]},{"matcher":"Read","hooks":[` + foreign + `]}]}}`
	require.NoError(t, os.WriteFile(altPath, []byte(original), 0o600))
	opts := Options{Items: func(agent string) ([]Item, error) {
		return []Item{Hooks(agent, agenthook.InstallOptions{
			ConfigPath: altPath,
			Executable: executable,
			Arguments:  []string{"example-hook"},
			Marker:     "example-hook",
			Hooks:      []agenthook.Hook{{Event: agenthook.EventPreToolUse, Matcher: agenthook.ToolBash}},
		})}, nil
	}}
	for _, args := range [][]string{{"--agent", "claude", "--check"}, {"--agent", "claude"}} {
		out, err := execute(t.Context(), opts, args...)
		require.ErrorIs(t, err, ErrNotReady)
		assert.Contains(t, out, altPath, args)
		assert.Contains(t, out, `(matcher "Bash")`, args)
		assert.Contains(t, out, `(matcher "Read")`, args)
		assert.Contains(t, out, `no longer contains "example-hook"`, args)
	}
	data, err := os.ReadFile(altPath)
	require.NoError(t, err)
	assert.JSONEq(t, original, string(data))
}

func TestSetupForeignKeepsCustomAdvice(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	report, err := Run(t.Context(), Options{
		Agents:       []string{"claude"},
		SetupCommand: "app setup",
		Items: func(string) ([]Item, error) {
			return []Item{{
				Name: "account",
				Install: func(context.Context) error {
					return fmt.Errorf("%w: owned by another account", agentmcp.ErrForeignServer)
				},
				Check: func(context.Context) (Status, error) {
					return Status{State: StateForeign, Reason: "Another account owns this item", NextStep: "Sign in to the account owner; app setup --replace"}, nil
				},
			}}, nil
		},
	})
	require.NoError(t, err)
	require.Len(t, report.Rows, 1)
	assert.Equal(t, StateForeign, report.Rows[0].State)
	assert.Equal(t, "Another account owns this item", report.Rows[0].Reason)
	assert.Equal(t, "Sign in to the account owner; app setup --replace", report.Rows[0].NextStep)
}

func TestSetupForwardedRefusalNamesItsOwnConfig(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	path := filepath.Join(dir, ".claude.json")
	original := []byte(`{"mcpServers":{"example":{"command":"other","_managedBy":"manager:example"}}}`)
	require.NoError(t, os.WriteFile(path, original, 0o600))
	checked := filepath.Join(other, "account.json")
	report, err := Run(t.Context(), Options{
		Agents:       []string{"claude"},
		SetupCommand: "app setup",
		Items: func(agent string) ([]Item, error) {
			mcp := MCP(agent, "example", agentmcp.Server{Command: "example"})
			return []Item{{
				Name:    "account",
				Install: mcp.Install,
				Check: func(context.Context) (Status, error) {
					return Status{State: StateMissing, Reason: "Not signed in", NextStep: "Sign in", ConfigPath: checked}, nil
				},
			}}, nil
		},
	})
	require.NoError(t, err)
	require.Len(t, report.Rows, 1)
	row := report.Rows[0]
	assert.Equal(t, StateForeign, row.State)
	assert.Contains(t, row.Reason, "manager")
	assert.Equal(t, path, row.ConfigPath)
	assert.Equal(t, `Remove or rename the MCP server "example" in `+path+`, then run app setup --agent claude`, row.NextStep)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, data)
}

func TestSetupForeignHookAdviceTrimsMarker(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("HOME", workspace)
	t.Setenv("USERPROFILE", workspace)
	t.Chdir(workspace)
	executable, err := os.Executable()
	require.NoError(t, err)
	path := filepath.Join(config, "settings.json")
	require.NoError(t, os.WriteFile(path, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"example example-hook"}]}]}}`), 0o600))
	opts := Options{Items: func(agent string) ([]Item, error) {
		return []Item{Hooks(agent, agenthook.InstallOptions{
			Executable: executable,
			Arguments:  []string{"example-hook"},
			Marker:     " example-hook ",
			Hooks:      []agenthook.Hook{{Event: agenthook.EventStop}},
		})}, nil
	}}
	for _, args := range [][]string{{"--agent", "claude", "--check"}, {"--agent", "claude"}} {
		out, err := execute(t.Context(), opts, args...)
		require.ErrorIs(t, err, ErrNotReady)
		assert.Contains(t, out, `no longer contains "example-hook"`, args)
	}
}

func TestSetupCheckOnlyCustomForeignFallsBackToRepair(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	report, err := Run(t.Context(), Options{
		Agents:        []string{"claude"},
		SetupCommand:  "app setup",
		RepairCommand: "app doctor",
		Items: func(string) ([]Item, error) {
			return []Item{{
				Name: "account",
				Check: func(context.Context) (Status, error) {
					return Status{State: StateForeign, Reason: "Another account owns this item"}, nil
				},
			}}, nil
		},
	})
	require.NoError(t, err)
	require.Len(t, report.Rows, 1)
	assert.Equal(t, StateForeign, report.Rows[0].State)
	assert.Equal(t, "app doctor", report.Rows[0].NextStep)
}
