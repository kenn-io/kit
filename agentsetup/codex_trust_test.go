package agentsetup

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/internal/codexapp"
	"go.kenn.io/kit/internal/codexapp/testserver"
)

func TestWrittenCodexHooks(t *testing.T) {
	old := codexapp.Hook{Key: "old:0", CurrentHash: "old", Source: "user", Enabled: true, TrustStatus: "untrusted", Command: "old"}
	newHook := codexapp.Hook{Key: "new:0", CurrentHash: "new", Source: "user", Enabled: true, TrustStatus: "untrusted", Command: "new"}
	shifted := old
	shifted.Key = "old:1"
	project := newHook
	project.CurrentHash, project.Source = "project", "project"
	disabled := newHook
	disabled.CurrentHash, disabled.Enabled = "disabled", false
	trusted := newHook
	trusted.CurrentHash, trusted.TrustStatus = "trusted", "trusted"
	assert.Equal(t, []codexapp.Hook{shifted, newHook}, written([]codexapp.Hook{old}, []codexapp.Hook{shifted, newHook, project, disabled, trusted}))
	project.CurrentHash = newHook.CurrentHash
	assert.Equal(t, []codexapp.Hook{newHook}, written([]codexapp.Hook{project}, []codexapp.Hook{project, newHook}))
	modified := newHook
	modified.TrustStatus = "modified"
	assert.Equal(t, []codexapp.Hook{modified}, written([]codexapp.Hook{old}, []codexapp.Hook{modified}))
	assert.Equal(t, []codexapp.Hook{shifted}, written([]codexapp.Hook{old}, []codexapp.Hook{shifted}))
	assert.Equal(t, []codexapp.Hook{newHook}, uniqueHooks([]codexapp.Hook{newHook, newHook}))
}

func TestConfirmHooks(t *testing.T) {
	hooks := []codexapp.Hook{{EventName: "Stop", Command: "echo test"}}
	for _, tc := range []struct {
		input string
		want  bool
	}{
		{"y\n", true}, {"YES\n", true}, {"n\n", false}, {"\n", false}, {"y", false},
	} {
		var out bytes.Buffer
		assert.Equal(t, tc.want, confirmHooks(t.Context(), strings.NewReader(tc.input), &out, "example setup", hooks))
		assert.Contains(t, out.String(), `Stop: "echo test"`)
	}
	out, err := os.CreateTemp(t.TempDir(), "closed")
	require.NoError(t, err)
	require.NoError(t, out.Close())
	assert.False(t, confirmHooks(t.Context(), strings.NewReader("y\n"), out, "example setup", hooks))
}

func TestTrustCodexConformance(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("Codex CLI is required for native conformance")
	}
	for _, tc := range []struct {
		name, answer             string
		terminal, trusted, delay bool
	}{
		{"yes", "yes\n", true, true, false}, {"no", "n\n", true, false, false}, {"blank", "\n", true, false, false}, {"eof", "", true, false, false}, {"nonterminal", "y\n", false, false, false}, {"delayed", "y\n", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, key := range []string{"HOME", "CODEX_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
				t.Setenv(key, dir)
			}
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			t.Chdir(dir)
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[features]\nplugins = false\n"), 0o600))
			executable, err := os.Executable()
			require.NoError(t, err)
			other := agenthook.InstallOptions{Executable: executable, Arguments: []string{"other-marker"}, Marker: "other-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
			_, err = agenthook.Install(agenthook.AgentCodex, other)
			require.NoError(t, err)
			var ours []agenthook.InstallOptions
			for _, event := range []agenthook.Event{agenthook.EventSessionStart, agenthook.EventStop, agenthook.EventSessionEnd} {
				marker := "our-marker-" + string(event)
				ours = append(ours, agenthook.InstallOptions{Executable: executable, Arguments: []string{marker}, Marker: marker, Hooks: []agenthook.Hook{{Event: event}}})
			}
			outside := agenthook.InstallOptions{Executable: executable, Arguments: []string{"outside-marker"}, Marker: "outside-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
			checks := 0
			in, writer, err := os.Pipe()
			require.NoError(t, err)
			defer in.Close()
			if tc.delay {
				go func() { time.Sleep(11 * time.Second); _, _ = writer.WriteString(tc.answer); _ = writer.Close() }()
			} else {
				_, err = writer.WriteString(tc.answer)
				require.NoError(t, err)
				require.NoError(t, writer.Close())
			}
			out, err := os.CreateTemp(dir, "output")
			require.NoError(t, err)
			defer out.Close()
			previous := isTerminal
			isTerminal = func(int) bool { return tc.terminal }
			t.Cleanup(func() { isTerminal = previous })
			opts := Options{Agents: []string{"codex"}, SetupCommand: "example agent setup", Items: func(string) ([]Item, error) {
				return []Item{{Name: "hooks", Install: func(ctx context.Context) error {
					for _, registration := range ours {
						if _, err := agenthook.Check(ctx, agenthook.AgentCodex, registration); err != nil {
							return err
						}
					}
					if _, err := agenthook.Install(agenthook.AgentCodex, outside); err != nil {
						return err
					}
					for _, registration := range ours {
						if _, err := agenthook.Install(agenthook.AgentCodex, registration); err != nil {
							return err
						}
					}
					return nil
				}, Check: func(ctx context.Context) (Status, error) {
					checks++
					status := Status{State: StateOK}
					for _, registration := range ours {
						result, err := agenthook.Check(ctx, agenthook.AgentCodex, registration)
						if err != nil {
							return Status{}, err
						}
						if result.State != agenthook.CheckOK {
							status = Status{State: State(result.State), Reason: result.Reason, NextStep: result.NextStep}
						}
					}
					return status, nil
				}}}, nil
			}}
			report, err := run(t.Context(), opts, in, out)
			require.NoError(t, err)
			if tc.trusted {
				assert.Equal(t, StateOK, report.Rows[0].State)
			} else {
				assert.Equal(t, StateUntrusted, report.Rows[0].State)
				assert.Contains(t, report.Rows[0].NextStep, "/hooks")
			}
			output, err := os.ReadFile(out.Name())
			require.NoError(t, err)
			if tc.terminal {
				assert.Contains(t, string(output), "Trust these 3 example hooks in Codex? [y/N]")
				assert.Contains(t, string(output), "our-marker")
				assert.NotContains(t, string(output), "other-marker")
				assert.NotContains(t, string(output), "outside-marker")
			} else {
				assert.Empty(t, output)
			}
			hooks, err := testSnapshot(t.Context())
			require.NoError(t, err)
			require.Len(t, hooks, 5)
			wantChecks := 1
			if tc.terminal {
				wantChecks++
			}
			if tc.trusted {
				wantChecks++
			}
			assert.Equal(t, wantChecks, checks)
			for _, hook := range hooks {
				if strings.Contains(hook.Command, "other-marker") || strings.Contains(hook.Command, "outside-marker") {
					assert.Equal(t, "untrusted", hook.TrustStatus)
				} else if tc.trusted {
					assert.Equal(t, "trusted", hook.TrustStatus)
				} else {
					assert.Equal(t, "untrusted", hook.TrustStatus)
				}
			}
		})
	}
}

func testSnapshot(ctx context.Context) ([]codexapp.Hook, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	client, err := codexapp.Start(ctx, "codex", cwd)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	hooks, _, err := codexapp.ListHooks(client, cwd)
	return hooks, err
}

func TestCodexConsentInstallAndWriteErrors(t *testing.T) {
	for _, partial := range []bool{true, false} {
		t.Run(fmt.Sprint("partial=", partial), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CODEX_HOME", dir)
			t.Setenv("SETUP_HELPER", "1")
			marker := filepath.Join(dir, "installed")
			t.Setenv("SETUP_CONSENT_MARKER", marker)
			testserver.InstallExecutable(t, "codex")
			previous := isTerminal
			isTerminal = func(int) bool { return true }
			t.Cleanup(func() { isTerminal = previous })
			in, writer, err := os.Pipe()
			require.NoError(t, err)
			defer in.Close()
			_, err = writer.WriteString("y\n")
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			out, err := os.CreateTemp(dir, "output")
			require.NoError(t, err)
			defer out.Close()
			executable, err := os.Executable()
			require.NoError(t, err)
			registration := agenthook.InstallOptions{Executable: executable, Arguments: []string{"example hook"}, Marker: "example hook", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
			opts := Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) {
				return []Item{{Name: "hooks", Install: func(ctx context.Context) error {
					_, err := agenthook.Check(ctx, agenthook.AgentCodex, registration)
					if err != nil {
						return err
					}
					if _, err := agenthook.Install(agenthook.AgentCodex, registration); err != nil {
						return err
					}
					if err := os.WriteFile(marker, []byte("installed"), 0o600); err != nil {
						return err
					}
					if partial {
						return errors.New("installation failed")
					}
					return nil
				}, Check: func(ctx context.Context) (Status, error) {
					result, err := agenthook.Check(ctx, agenthook.AgentCodex, registration)
					return Status{State: State(result.State), Reason: result.Reason, NextStep: result.NextStep}, err
				}}}, nil
			}}
			report, err := run(t.Context(), opts, in, out)
			require.NoError(t, err)
			output, err := os.ReadFile(out.Name())
			require.NoError(t, err)
			assert.Equal(t, StateFailed, report.Rows[0].State)
			if partial {
				assert.Empty(t, output)
				assert.Contains(t, report.Rows[0].Reason, "installation failed")
			} else {
				assert.Contains(t, string(output), "Trust these 1 example hooks")
				assert.Contains(t, report.Rows[0].Reason, "write failed")
			}
		})
	}
}

func TestConfirmHooksCancellation(t *testing.T) {
	in, writer, err := os.Pipe()
	require.NoError(t, err)
	defer in.Close()
	defer writer.Close()
	ctx, cancel := context.WithCancel(t.Context())
	prompted := make(chan struct{})
	out := &signalWriter{ready: prompted}
	done := make(chan bool, 1)
	go func() {
		done <- confirmHooks(ctx, in, out, "example setup", []codexapp.Hook{{EventName: "Stop", Command: "example"}})
	}()
	<-prompted
	cancel()
	select {
	case accepted := <-done:
		assert.False(t, accepted)
	case <-time.After(2 * time.Second):
		require.FailNow(t, "prompt did not stop on cancellation")
	}
}

type signalWriter struct {
	ready  chan struct{}
	writes int
}

func (w *signalWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == 2 {
		close(w.ready)
	}
	return len(p), nil
}

func TestBuiltinHooksConsent(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("Codex CLI is required for native conformance")
	}
	dir := t.TempDir()
	for _, key := range []string{"HOME", "CODEX_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, dir)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[features]\nplugins = false\n"), 0o600))
	executable, err := os.Executable()
	require.NoError(t, err)
	registration := agenthook.InstallOptions{Executable: executable, Arguments: []string{"builtin-marker"}, Marker: "builtin-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
	opts := Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) { return []Item{Hooks("codex", registration)}, nil }}
	previous := isTerminal
	isTerminal = func(int) bool { return true }
	t.Cleanup(func() { isTerminal = previous })
	firstPromptSeen := false
	for _, checkOnly := range []bool{false, false, true} {
		in, writer, err := os.Pipe()
		require.NoError(t, err)
		_, err = writer.WriteString("y\n")
		require.NoError(t, err)
		require.NoError(t, writer.Close())
		out, err := os.CreateTemp(dir, "output")
		require.NoError(t, err)
		opts.CheckOnly = checkOnly
		report, err := run(t.Context(), opts, in, out)
		require.NoError(t, err)
		assert.Equal(t, StateOK, report.Rows[0].State)
		data, err := os.ReadFile(out.Name())
		require.NoError(t, err)
		if checkOnly || firstPromptSeen {
			assert.Empty(t, data)
		} else {
			assert.Contains(t, string(data), "Trust these 1 example hooks")
			firstPromptSeen = true
		}
		require.NoError(t, in.Close())
		require.NoError(t, out.Close())
	}
}

func TestUncertainBaselineDoesNotPrompt(t *testing.T) {
	in, writer, err := os.Pipe()
	require.NoError(t, err)
	defer in.Close()
	_, err = writer.WriteString("y\n")
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	out, err := os.CreateTemp(t.TempDir(), "output")
	require.NoError(t, err)
	defer out.Close()
	previous := isTerminal
	isTerminal = func(int) bool { return true }
	t.Cleanup(func() { isTerminal = previous })
	observation := codexapp.Observation{Path: "config", Marker: "example", Workspace: "workspace"}
	installed := false
	opts := Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) {
		return []Item{{Name: "hooks", Install: func(ctx context.Context) error { codexapp.Observe(ctx, observation); installed = true; return nil }, Check: func(ctx context.Context) (Status, error) {
			after := observation
			after.Known = installed
			after.Hooks = []codexapp.Hook{{Source: "user", Key: "key", CurrentHash: "hash", Command: "example", TrustStatus: "untrusted", Enabled: true}}
			codexapp.Observe(ctx, after)
			return Status{State: StateUntrusted}, nil
		}}}, nil
	}}
	report, err := run(t.Context(), opts, in, out)
	require.NoError(t, err)
	assert.Equal(t, StateUntrusted, report.Rows[0].State)
	data, err := os.ReadFile(out.Name())
	require.NoError(t, err)
	assert.Empty(t, data)
}

func TestCodexConsentJSONOutput(t *testing.T) {
	t.Setenv("SETUP_HELPER", "1")
	testserver.InstallExecutable(t, "codex")
	previous := isTerminal
	isTerminal = func(int) bool { return true }
	t.Cleanup(func() { isTerminal = previous })
	in, writer, err := os.Pipe()
	require.NoError(t, err)
	defer in.Close()
	_, err = writer.WriteString("y\n")
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	errOut, err := os.CreateTemp(t.TempDir(), "stderr")
	require.NoError(t, err)
	defer errOut.Close()
	observation := codexapp.Observation{Path: "config", Marker: "example", Workspace: "workspace", Known: true}
	installed := false
	opts := Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) {
		return []Item{{Name: "hooks", Install: func(ctx context.Context) error { codexapp.Observe(ctx, observation); installed = true; return nil }, Check: func(ctx context.Context) (Status, error) {
			after := observation
			if installed {
				after.Hooks = []codexapp.Hook{{Source: "user", Key: "key", CurrentHash: "hash", Command: "example", TrustStatus: "untrusted", Enabled: true}}
			}
			codexapp.Observe(ctx, after)
			return Status{State: StateUntrusted, NextStep: "Review hooks"}, nil
		}}}, nil
	}}
	var stdout bytes.Buffer
	cmd := NewCommand(opts)
	cmd.SetIn(in)
	cmd.SetOut(&stdout)
	cmd.SetErr(errOut)
	cmd.SetArgs([]string{"--json"})
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	require.ErrorIs(t, cmd.ExecuteContext(t.Context()), ErrNotReady)
	var report Report
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &report))
	require.Len(t, report.Rows, 1)
	assert.Equal(t, StateFailed, report.Rows[0].State)
	prompt, err := os.ReadFile(errOut.Name())
	require.NoError(t, err)
	assert.Contains(t, string(prompt), "Trust these 1 example hooks")
}

func TestCustomHookInstallWithoutPrecheck(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("Codex CLI is required for native conformance")
	}
	dir := t.TempDir()
	for _, key := range []string{"HOME", "CODEX_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, dir)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[features]\nplugins = false\n"), 0o600))
	executable, err := os.Executable()
	require.NoError(t, err)
	registration := agenthook.InstallOptions{Executable: executable, Arguments: []string{"custom-marker"}, Marker: "custom-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
	opts := Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) {
		return []Item{{Name: "hooks", Install: func(context.Context) error {
			_, err := agenthook.Install(agenthook.AgentCodex, registration)
			return err
		}, Check: func(ctx context.Context) (Status, error) {
			result, err := agenthook.Check(ctx, agenthook.AgentCodex, registration)
			return Status{State: State(result.State), Reason: result.Reason, NextStep: result.NextStep}, err
		}}, {Name: "other", Install: func(context.Context) error { return errors.New("other item failed") }, Check: func(context.Context) (Status, error) { return Status{State: StateOK}, nil }}}, nil
	}}
	previous := isTerminal
	isTerminal = func(int) bool { return true }
	t.Cleanup(func() { isTerminal = previous })
	in, writer, err := os.Pipe()
	require.NoError(t, err)
	defer in.Close()
	_, err = writer.WriteString("y\n")
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	out, err := os.CreateTemp(dir, "output")
	require.NoError(t, err)
	defer out.Close()
	report, err := run(t.Context(), opts, in, out)
	require.NoError(t, err)
	assert.Equal(t, StateOK, report.Rows[0].State)
	assert.Equal(t, StateFailed, report.Rows[1].State)
	data, err := os.ReadFile(out.Name())
	require.NoError(t, err)
	assert.Contains(t, string(data), "Trust these 1 example hooks")
	hooks, err := testSnapshot(t.Context())
	require.NoError(t, err)
	require.Len(t, hooks, 1)
	assert.Equal(t, "trusted", hooks[0].TrustStatus)
}

func TestConsentForHookWithShiftedKey(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("Codex CLI is required for native conformance")
	}
	dir := t.TempDir()
	for _, key := range []string{"HOME", "CODEX_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, dir)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[features]\nplugins = false\n"), 0o600))
	executable, err := os.Executable()
	require.NoError(t, err)
	first := agenthook.InstallOptions{Executable: executable, Arguments: []string{"first-marker"}, Marker: "first-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop, Matcher: "first"}}}
	ours := agenthook.InstallOptions{Executable: executable, Arguments: []string{"owned-marker"}, Marker: "owned-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop, Matcher: "second"}}}
	_, err = agenthook.Install(agenthook.AgentCodex, first)
	require.NoError(t, err)
	_, err = agenthook.Install(agenthook.AgentCodex, ours)
	require.NoError(t, err)
	before, err := testSnapshot(t.Context())
	require.NoError(t, err)
	require.Len(t, before, 2)
	opts := Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) {
		return []Item{{Name: "hooks", Install: func(context.Context) error {
			_, err := agenthook.Uninstall(agenthook.AgentCodex, "", first.Marker)
			return err
		}, Check: func(ctx context.Context) (Status, error) {
			result, err := agenthook.Check(ctx, agenthook.AgentCodex, ours)
			return Status{State: State(result.State), Reason: result.Reason, NextStep: result.NextStep}, err
		}}}, nil
	}}
	previous := isTerminal
	isTerminal = func(int) bool { return true }
	t.Cleanup(func() { isTerminal = previous })
	in, writer, err := os.Pipe()
	require.NoError(t, err)
	defer in.Close()
	_, err = writer.WriteString("y\n")
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	out, err := os.CreateTemp(dir, "output")
	require.NoError(t, err)
	defer out.Close()
	report, err := run(t.Context(), opts, in, out)
	require.NoError(t, err)
	assert.Equal(t, StateOK, report.Rows[0].State)
	after, err := testSnapshot(t.Context())
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, "trusted", after[0].TrustStatus)
	for _, hook := range before {
		if strings.Contains(hook.Command, "owned-marker") {
			assert.NotEqual(t, hook.Key, after[0].Key)
			assert.Equal(t, hook.CurrentHash, after[0].CurrentHash)
		}
	}
}
