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
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/agentmcp"
	"go.kenn.io/kit/internal/codexapp"
	"go.kenn.io/kit/internal/codexapp/testserver"
)

func TestNewHooks(t *testing.T) {
	old := codexapp.Hook{Key: "old:0", SourcePath: "user", CurrentHash: "old", Enabled: true, TrustStatus: "untrusted", Command: "old"}
	shifted := old
	shifted.Key = "old:1"
	fresh := codexapp.Hook{Key: "new:0", SourcePath: "user", CurrentHash: "new", Enabled: true, TrustStatus: "untrusted", Command: "new"}
	project := fresh
	project.SourcePath = "project"
	assert.Equal(t, []codexapp.Hook{fresh}, newHooks([]codexapp.Hook{old, project}, []codexapp.Hook{shifted, fresh, fresh}))
	assert.Empty(t, newHooks([]codexapp.Hook{old}, []codexapp.Hook{shifted}))
}

func TestConfirmHooks(t *testing.T) {
	hooks := []codexapp.Hook{{EventName: "Stop", Command: "echo test"}}
	for _, tc := range []struct {
		input string
		want  bool
	}{
		{"y\n", true}, {"YES\n", true}, {"n\n", false}, {"\n", false}, {"", false}, {"y", false},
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
		{"no", "n\n", true, false, false}, {"nonterminal", "y\n", false, false, false}, {"delayed", "y\n", true, true, true},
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
			first := agenthook.InstallOptions{Executable: executable, Arguments: []string{"first-marker"}, Marker: "first-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop, Matcher: "first"}}}
			shifted := agenthook.InstallOptions{Executable: executable, Arguments: []string{"shifted-marker"}, Marker: "shifted-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop, Matcher: "second"}}}
			_, err = agenthook.Install(agenthook.AgentCodex, first)
			require.NoError(t, err)
			_, err = agenthook.Install(agenthook.AgentCodex, shifted)
			require.NoError(t, err)
			before, err := testSnapshot(t.Context())
			require.NoError(t, err)
			var previousHook codexapp.Hook
			for _, hook := range before {
				if strings.Contains(hook.Command, "shifted-marker") {
					previousHook = hook
				}
			}
			require.NotEmpty(t, previousHook.Key)
			require.NotEmpty(t, previousHook.CurrentHash)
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
			out, err := os.CreateTemp(dir, "output")
			require.NoError(t, err)
			defer out.Close()
			outputReader, outputWriter, err := os.Pipe()
			require.NoError(t, err)
			defer outputReader.Close()
			defer outputWriter.Close()
			promptWritten := make(chan struct{})
			outputDone := make(chan struct{})
			go func() {
				defer close(outputDone)
				var captured strings.Builder
				buf := make([]byte, 4096)
				promptSignaled := false
				for {
					n, err := outputReader.Read(buf)
					if n > 0 {
						_, _ = out.Write(buf[:n])
						_, _ = captured.Write(buf[:n])
						if !promptSignaled && strings.Contains(captured.String(), "Trust these") {
							close(promptWritten)
							promptSignaled = true
						}
					}
					if err != nil {
						return
					}
				}
			}()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var answerDone chan struct{}
			if tc.delay {
				answerDone = make(chan struct{})
				go func() {
					defer close(answerDone)
					select {
					case <-promptWritten:
						_, _ = writer.WriteString(tc.answer)
					case <-ctx.Done():
					}
					_ = writer.Close()
				}()
			} else {
				_, err = writer.WriteString(tc.answer)
				require.NoError(t, err)
				require.NoError(t, writer.Close())
			}
			previous := isTerminal
			isTerminal = func(int) bool { return tc.terminal }
			t.Cleanup(func() { isTerminal = previous })
			opts := Options{Agents: []string{"codex"}, SetupCommand: "example agent setup", Items: func(string) ([]Item, error) {
				return []Item{{Name: "custom hook", Install: func(context.Context) error {
					if _, err := agenthook.Uninstall(agenthook.AgentCodex, "", first.Marker); err != nil {
						return err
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
				}}, {Name: "shifted hook", Install: func(context.Context) error { return nil }, Check: func(ctx context.Context) (Status, error) {
					result, err := agenthook.Check(ctx, agenthook.AgentCodex, shifted)
					return Status{State: State(result.State), Reason: result.Reason, NextStep: result.NextStep}, err
				}}, {Name: "other", Install: func(context.Context) error { return errors.New("other item failed") }, Check: func(context.Context) (Status, error) { return Status{State: StateOK}, nil }}}, nil
			}}
			report, err := run(ctx, opts, in, outputWriter)
			require.NoError(t, err)
			cancel()
			require.NoError(t, outputWriter.Close())
			<-outputDone
			if answerDone != nil {
				<-answerDone
			}
			assert.Equal(t, StateUntrusted, report.Rows[1].State)
			assert.Equal(t, StateFailed, report.Rows[2].State)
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
				assert.NotContains(t, string(output), "shifted-marker")
			} else {
				assert.Empty(t, output)
			}
			hooks, err := testSnapshot(t.Context())
			require.NoError(t, err)
			require.Len(t, hooks, 6)
			wantChecks := 1
			if tc.trusted {
				wantChecks++
			}
			assert.Equal(t, wantChecks, checks)
			sawShifted := false
			for _, hook := range hooks {
				if strings.Contains(hook.Command, "other-marker") || strings.Contains(hook.Command, "outside-marker") || strings.Contains(hook.Command, "shifted-marker") {
					assert.Equal(t, "untrusted", hook.TrustStatus)
					if strings.Contains(hook.Command, "shifted-marker") {
						sawShifted = true
						assert.NotEqual(t, previousHook.Key, hook.Key)
						assert.Equal(t, previousHook.CurrentHash, hook.CurrentHash)
					}
				} else if tc.trusted {
					assert.Equal(t, "trusted", hook.TrustStatus)
				} else {
					assert.Equal(t, "untrusted", hook.TrustStatus)
				}
			}
			assert.True(t, sawShifted)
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

func TestFailedInstallSkipsConsent(t *testing.T) {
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
		return []Item{{Name: "hooks", Install: func(context.Context) error {
			if _, err := agenthook.Install(agenthook.AgentCodex, registration); err != nil {
				return err
			}
			if err := os.WriteFile(marker, []byte("installed"), 0o600); err != nil {
				return err
			}
			return errors.New("installation failed")
		}, Check: func(ctx context.Context) (Status, error) {
			result, err := agenthook.Check(ctx, agenthook.AgentCodex, registration)
			return Status{State: State(result.State), Reason: result.Reason, NextStep: result.NextStep}, err
		}}}, nil
	}}
	report, err := run(t.Context(), opts, in, out)
	require.NoError(t, err)
	assert.Equal(t, StateFailed, report.Rows[0].State)
	assert.Contains(t, report.Rows[0].Reason, "installation failed")
	output, err := os.ReadFile(out.Name())
	require.NoError(t, err)
	assert.Empty(t, output)
}

func TestConfirmHooksCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows console cancellation is covered by TestConsentWindowsConsole")
	}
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

func TestSnapshotErrorAndCheckOnly(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	previous := isTerminal
	isTerminal = func(int) bool { return true }
	t.Cleanup(func() { isTerminal = previous })
	for _, checkOnly := range []bool{false, true} {
		t.Run(fmt.Sprint("check=", checkOnly), func(t *testing.T) {
			in, writer, err := os.Pipe()
			require.NoError(t, err)
			defer in.Close()
			_, err = writer.WriteString("y\n")
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			out, err := os.CreateTemp(t.TempDir(), "output")
			require.NoError(t, err)
			defer out.Close()
			installs := 0
			opts := Options{Agents: []string{"codex"}, SetupCommand: "example setup", CheckOnly: checkOnly, Items: func(string) ([]Item, error) {
				return []Item{{Name: "custom", Install: func(context.Context) error { installs++; return nil }, Check: func(context.Context) (Status, error) {
					return Status{State: StateUntrusted}, nil
				}}}, nil
			}}
			report, err := run(t.Context(), opts, in, out)
			require.NoError(t, err)
			assert.Equal(t, StateUntrusted, report.Rows[0].State)
			if checkOnly {
				assert.Zero(t, installs)
			} else {
				assert.Equal(t, 1, installs)
			}
			data, err := os.ReadFile(out.Name())
			require.NoError(t, err)
			if checkOnly {
				assert.Empty(t, data)
			} else {
				assert.Contains(t, string(data), "Could not inspect Codex hooks")
			}
		})
	}
}

func TestCodexConsentJSONOutput(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SETUP_HELPER", "1")
	t.Setenv("CODEX_HOME", dir)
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
	errOut, err := os.CreateTemp(dir, "stderr")
	require.NoError(t, err)
	defer errOut.Close()
	opts := Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) {
		return []Item{{Name: "custom hook", Install: func(context.Context) error { return os.WriteFile(marker, []byte("installed"), 0o600) }, Check: func(ctx context.Context) (Status, error) {
			codexapp.ReportHooks(ctx, cwdForTest(t), []codexapp.Hook{{SourcePath: filepath.Join(dir, "hooks.json"), Key: "key", CurrentHash: "new", Command: "example", TrustStatus: "untrusted", Enabled: true}})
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
	assert.Equal(t, StateUntrusted, report.Rows[0].State)
	prompt, err := os.ReadFile(errOut.Name())
	require.NoError(t, err)
	assert.Contains(t, string(prompt), "Trust these 1 example hooks")
}

func TestConsentReplacesEarlierCheckFailure(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("SETUP_HELPER", "1")
	t.Setenv("SETUP_TRUST_WRITE_SUCCESS", "1")
	path := filepath.Join(dir, "hooks.json")
	t.Setenv("SETUP_CONSENT_MARKER", path)
	executable := testserver.InstallExecutable(t, "codex")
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
	registration := agenthook.InstallOptions{Executable: executable, Arguments: []string{"example hook"}, Marker: "example hook", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
	checks := 0
	item := Item{Name: "custom hook", Install: func(context.Context) error {
		_, err := agenthook.Install(agenthook.AgentCodex, registration)
		return err
	}, Check: func(ctx context.Context) (Status, error) {
		checks++
		codexapp.ReportHooks(ctx, cwdForTest(t), []codexapp.Hook{{SourcePath: path, Key: path + ":stop:0:0", CurrentHash: "new", Command: "example hook", TrustStatus: "untrusted", Enabled: true}})
		if checks == 1 {
			return Status{}, errors.New("initial check failed")
		}
		return Status{State: StateOK}, nil
	}}
	options := Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) { return []Item{item}, nil }}
	report, err := run(t.Context(), options, in, out)
	require.NoError(t, err)
	assert.Equal(t, StateOK, report.Rows[0].State)
	assert.Equal(t, 2, checks)
	assert.Zero(t, report.ExitCode())
	output, err := os.ReadFile(out.Name())
	require.NoError(t, err)
	assert.Contains(t, string(output), "Trust these 1 example hooks")
}

func TestMCPOnlySkipsHookDiscovery(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SETUP_HELPER", "1")
	launches := filepath.Join(dir, "launches")
	t.Setenv("SETUP_LAUNCHES", launches)
	testserver.InstallExecutable(t, "codex")
	previous := isTerminal
	isTerminal = func(int) bool { return true }
	t.Cleanup(func() { isTerminal = previous })
	in, writer, err := os.Pipe()
	require.NoError(t, err)
	defer in.Close()
	require.NoError(t, writer.Close())
	out, err := os.CreateTemp(dir, "output")
	require.NoError(t, err)
	defer out.Close()
	item := MCP("codex", "example", agentmcp.Server{Command: "example"})
	installed := false
	item.Install = func(context.Context) error { installed = true; return nil }
	item.Check = func(context.Context) (Status, error) { return Status{State: StateOK}, nil }
	report, err := run(t.Context(), Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) { return []Item{item}, nil }}, in, out)
	require.NoError(t, err)
	assert.True(t, installed)
	assert.Equal(t, StateOK, report.Rows[0].State)
	_, err = os.Stat(launches)
	assert.ErrorIs(t, err, os.ErrNotExist)
}

func cwdForTest(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	return cwd
}

func TestHookWorkspaceConsent(t *testing.T) {
	dir := t.TempDir()
	workspace := filepath.Join(dir, "workspace")
	require.NoError(t, os.Mkdir(workspace, 0o700))
	t.Chdir(dir)
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("SETUP_HELPER", "1")
	t.Setenv("SETUP_HOOKS_ENABLED_WORKSPACE", workspace)
	t.Setenv("SETUP_CONSENT_MARKER", filepath.Join(dir, "hooks.json"))
	executable := testserver.InstallExecutable(t, "codex")
	registration := agenthook.InstallOptions{WorkspaceDir: workspace, Executable: executable, Arguments: []string{"example hook"}, Marker: "example hook", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
	item := Hooks("codex", registration)
	check := item.Check
	checks := 0
	item.Check = func(ctx context.Context) (Status, error) { checks++; return check(ctx) }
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
	report, err := run(t.Context(), Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) { return []Item{item}, nil }}, in, out)
	require.NoError(t, err)
	assert.Equal(t, StateUntrusted, report.Rows[0].State)
	data, err := os.ReadFile(out.Name())
	require.NoError(t, err)
	assert.Contains(t, string(data), "Trust these 1 example hooks")
	assert.Contains(t, string(data), "write failed")
	assert.Equal(t, 1, checks)
}

func TestHookReports(t *testing.T) {
	first := codexapp.Hook{SourcePath: "user", Key: "first", CurrentHash: "hash", Command: "example", Enabled: true, TrustStatus: "untrusted"}
	second, fresh := first, first
	second.Key, fresh.Key = "second", "fresh"
	before := map[string][]codexapp.Hook{"one": {first, second}, "two": {first, second}}
	reports := newHookReports(before, 2)
	reports.callback(0)("one", []codexapp.Hook{first})
	reports.callback(1)("two", []codexapp.Hook{second, fresh})
	unreported := fresh
	unreported.Key = "unreported"
	reports.callback(0)("not snapshotted", []codexapp.Hook{unreported})
	assert.Equal(t, []codexapp.Hook{fresh}, reports.newHooks())
}
