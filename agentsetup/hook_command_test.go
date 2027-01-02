package agentsetup_test

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentsetup"
	"go.kenn.io/kit/cliargs"
)

func executeHook(t *testing.T, options func(agenthook.Agent, agentsetup.HookOperation) (agenthook.InstallOptions, error), args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := agentsetup.NewHookCommand(options)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(t.Context())
	return out.String(), err
}

func TestHookCommandLifecycle(t *testing.T) {
	config, workspace := t.TempDir(), t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	t.Setenv("HOME", workspace)
	t.Setenv("USERPROFILE", workspace)
	path := filepath.Join(config, "settings.json")
	const original = `{"unrelated":"private-setting","hooks":{"Stop":[{"hooks":[{"type":"command","command":"other-hook"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	read := func() string {
		b, err := os.ReadFile(path)
		require.NoError(t, err)
		return string(b)
	}
	exe := filepath.Join(workspace, "example.exe")
	require.NoError(t, os.WriteFile(exe, []byte("not an executable program"), 0o700))
	opts := agenthook.InstallOptions{ConfigPath: path, WorkspaceDir: workspace, Executable: exe, Arguments: []string{"--example-hook"}, Marker: "--example-hook", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
	run := func(args ...string) (string, error) {
		return executeHook(t, func(agent agenthook.Agent, op agentsetup.HookOperation) (agenthook.InstallOptions, error) {
			require.Equal(t, agenthook.AgentClaude, agent)
			if op == agentsetup.HookUninstall {
				return agenthook.InstallOptions{ConfigPath: path, Marker: opts.Marker}, nil
			}
			_, err := os.Stat(exe)
			return opts, err
		}, append([]string{"--harness", "Claude"}, args...)...)
	}

	out, err := run("status")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	require.Contains(t, out, "missing")
	require.Equal(t, original, read())
	out, err = run("install", "--dry-run")
	require.NoError(t, err)
	require.Contains(t, out, "would update")
	require.NotContains(t, out, "private-setting")
	require.Equal(t, original, read())

	out, err = run("install")
	require.NoError(t, err)
	require.Contains(t, out, "updated")
	installed := read()
	require.Contains(t, installed, "other-hook")
	require.Contains(t, installed, opts.Marker)
	out, err = run("install")
	require.NoError(t, err)
	require.Contains(t, out, "unchanged")
	out, err = run("check")
	require.NoError(t, err)
	require.Contains(t, out, "ok")
	require.Equal(t, installed, read())

	// Removing stale hooks doesn't depend on the old executable or events.
	require.NoError(t, os.Remove(exe))
	out, err = run("uninstall", "--dry-run")
	require.NoError(t, err)
	require.Contains(t, out, "would update")
	require.Equal(t, installed, read())
	_, err = run("uninstall")
	require.NoError(t, err)
	require.JSONEq(t, original, read())
	out, err = run("uninstall")
	require.NoError(t, err)
	require.Contains(t, out, "unchanged")
}

func TestHookCommandRequiresExplicitTarget(t *testing.T) {
	rejected := errors.New("not supported by application")
	calls := 0
	options := func(agenthook.Agent, agentsetup.HookOperation) (agenthook.InstallOptions, error) {
		calls++
		return agenthook.InstallOptions{}, rejected
	}
	out, err := executeHook(t, options)
	require.NoError(t, err)
	require.Contains(t, out, "install")
	for _, args := range [][]string{
		{"install"},
		{"install", "--harness", "unknown"},
		{"install", "--harness", "claude", "--harness", "codex"},
		{"uninstall", "all"},
	} {
		_, err := executeHook(t, options, args...)
		require.Error(t, err)
	}
	require.Zero(t, calls)
	_, err = executeHook(t, options, "install", "--harness", "claude")
	require.ErrorIs(t, err, rejected)
}

func TestHookCommandNestedMountAndScope(t *testing.T) {
	active := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", active)
	projectPath := filepath.Join(t.TempDir(), "settings.json")
	run := func(args ...string) (string, error) {
		var project, agentOutput bool
		hook := agentsetup.NewHookCommand(func(target agenthook.Agent, _ agentsetup.HookOperation) (agenthook.InstallOptions, error) {
			require.Equal(t, agenthook.AgentClaude, target)
			require.True(t, agentOutput)
			opts := agenthook.InstallOptions{
				Executable: "example", Arguments: []string{"--example-hook"}, Marker: "--example-hook",
				Hooks: []agenthook.Hook{{Event: agenthook.EventStop}},
			}
			if project {
				opts.ConfigPath = projectPath
			}
			return opts, nil
		})
		hook.Use = "hook"
		hook.PersistentFlags().BoolVar(&project, "project", false, "configure this project")
		agent := &cobra.Command{Use: "agent"}
		agent.AddCommand(hook)
		root := &cobra.Command{Use: "example", SilenceErrors: true, SilenceUsage: true}
		root.PersistentFlags().BoolVar(&agentOutput, "agent", false, "use agent output")
		root.AddCommand(agent)
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs(append([]string{"agent", "hook", "--project", "--agent", "--harness", "claude"}, args...))
		err := root.ExecuteContext(t.Context())
		return out.String(), err
	}
	out, err := run("install", "--dry-run")
	require.NoError(t, err)
	require.Contains(t, out, projectPath)
	require.NoFileExists(t, projectPath)
	_, err = run("install")
	require.NoError(t, err)
	require.FileExists(t, projectPath)
	out, err = run("status")
	require.ErrorIs(t, err, agentsetup.ErrNotReady)
	require.Contains(t, out, "unknown")
	require.Contains(t, out, "outside the active user config")
	require.NoFileExists(t, filepath.Join(active, "settings.json"))
}

func ExampleNewHookCommand() {
	root := &cobra.Command{Use: "example"}
	hook := agentsetup.NewHookCommand(func(_ agenthook.Agent, _ agentsetup.HookOperation) (agenthook.InstallOptions, error) {
		return agenthook.InstallOptions{
			Executable: "example", Arguments: []string{"--example-session-hook"},
			Marker: "--example-session-hook", Hooks: []agenthook.Hook{{Event: agenthook.EventSessionStart}},
		}, nil
	})
	root.AddCommand(hook)
	for _, cmd := range hook.Commands() {
		fmt.Println(cmd.CommandPath())
	}
	// Output:
	// example agent-hook install
	// example agent-hook status
	// example agent-hook uninstall
}

func TestHookCommandLeavesForeignHooks(t *testing.T) {
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	path := filepath.Join(config, "settings.json")
	const foreign = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"example --example-hook # skillshare:example"}]}]}}`
	require.NoError(t, os.WriteFile(path, []byte(foreign), 0o600))
	options := func(agenthook.Agent, agentsetup.HookOperation) (agenthook.InstallOptions, error) {
		return agenthook.InstallOptions{ConfigPath: path, Executable: "/opt/example", Arguments: []string{"--example-hook"}, Marker: "--example-hook", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}, nil
	}

	out, err := executeHook(t, options, "--harness", "claude", "install")
	require.ErrorIs(t, err, agenthook.ErrForeignHook)
	require.Equal(t, `claude: Stop hook "example --example-hook # skillshare:example" is not recorded as written by agent-hook (managed by skillshare); pass --replace to take it over`+"\n", out)

	out, err = executeHook(t, options, "--harness", "claude", "install", "--replace")
	require.NoError(t, err)
	require.Contains(t, out, "updated")
}

func TestHookCommandUninstallRemovesUnrecordedHooks(t *testing.T) {
	config := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", config)
	path := filepath.Join(config, "settings.json")
	opts := agenthook.InstallOptions{ConfigPath: path, Executable: "/opt/example", Arguments: []string{"--example-hook"}, Marker: "--example-hook", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
	planned, err := agenthook.PlanInstall(agenthook.AgentClaude, opts)
	require.NoError(t, err)
	// Written before kit kept records, beside another manager's entry.
	const foreign = `{"type":"command","command":"example --example-hook # skillshare:example"}`
	legacy := strings.Replace(string(planned.Data), `"hooks": [`, `"hooks": [`+foreign+`,`, 1)
	require.NoError(t, os.WriteFile(path, []byte(legacy), 0o600))
	options := func(_ agenthook.Agent, op agentsetup.HookOperation) (agenthook.InstallOptions, error) {
		if op == agentsetup.HookUninstall {
			return agenthook.InstallOptions{ConfigPath: path, Marker: opts.Marker}, nil
		}
		return opts, nil
	}

	out, err := executeHook(t, options, "--harness", "claude", "uninstall")

	require.ErrorIs(t, err, agenthook.ErrForeignHook)
	require.Contains(t, out, "updated")
}

func TestHookCommandRejectsUnknownSubcommand(t *testing.T) {
	options := func(agenthook.Agent, agentsetup.HookOperation) (agenthook.InstallOptions, error) {
		return agenthook.InstallOptions{}, errors.New("should not resolve options for unknown subcommand")
	}

	// Standalone.
	_, err := executeHook(t, options, "instal", "--harness", "claude")
	require.ErrorContains(t, err, `unknown command "instal"`)
	require.ErrorContains(t, err, "Did you mean this?\n\tinstall")

	// Mounted under a parent root without cliargs.RefuseExtra.
	hook := agentsetup.NewHookCommand(options)
	assert.Equal(t, "true", hook.Annotations[cliargs.HelpOnlyAnnotation])
	root := &cobra.Command{Use: "app", SilenceErrors: true, SilenceUsage: true}
	root.AddCommand(hook)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"agent-hook", "instal", "--harness", "claude"})
	err = root.ExecuteContext(t.Context())
	require.ErrorContains(t, err, `unknown command "instal" for "app agent-hook"`)
	require.ErrorContains(t, err, "Did you mean this?\n\tinstall")

	// No subcommand prints help and succeeds.
	out.Reset()
	root.SetArgs([]string{"agent-hook"})
	require.NoError(t, root.ExecuteContext(t.Context()))
	assert.Contains(t, out.String(), "install")
}

func TestSetupRefusesOpenCodeV1WithActionableNextStep(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX script fixture")
	}
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "opencode"), []byte("#!/bin/sh\necho 1.19.6\n"), 0o700))
	t.Setenv("PATH", bin)
	configPath := filepath.Join(t.TempDir(), "plugins", "agenthook", "tui.js")

	report, err := agentsetup.Run(t.Context(), agentsetup.Options{
		Agents:       []string{"opencode"},
		SetupCommand: "app setup",
		Items: func(agent string) ([]agentsetup.Item, error) {
			return []agentsetup.Item{
				agentsetup.Hooks(agent, agenthook.InstallOptions{
					ConfigPath: configPath,
					Executable: "/opt/example",
					Arguments:  []string{"example-marker"},
					Marker:     "example-marker",
				}),
			}, nil
		},
	})
	require.NoError(t, err)
	require.Len(t, report.Rows, 1)
	assert.Equal(t, agentsetup.StateFailed, report.Rows[0].State)
	assert.Contains(t, report.Rows[0].Reason, "OpenCode 1.19.6")
	assert.Equal(t, "Install OpenCode 2 (@opencode/cli), then run app setup --agent opencode", report.Rows[0].NextStep)
	assert.Equal(t, 1, report.ExitCode())
	assert.NoFileExists(t, configPath)
	var text bytes.Buffer
	require.NoError(t, report.WriteText(&text, "app setup --check"))
	assert.Contains(t, text.String(), "Install OpenCode 2 (@opencode/cli), then run app setup --agent opencode")
}
