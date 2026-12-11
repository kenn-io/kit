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
	modified, trusted, managed, disabled, unhashed := fresh, fresh, fresh, fresh, fresh
	modified.Key, modified.TrustStatus = "modified", "modified"
	trusted.Key, trusted.TrustStatus = "trusted", "trusted"
	managed.Key, managed.TrustStatus = "managed", "managed"
	disabled.Key, disabled.Enabled = "disabled", false
	unhashed.Key, unhashed.CurrentHash = "unhashed", ""
	assert.Equal(t, []codexapp.Hook{modified}, newHooks(nil, []codexapp.Hook{trusted, managed, disabled, unhashed, modified}))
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
			workspace := filepath.Join(dir, "workspace")
			require.NoError(t, os.Mkdir(workspace, 0o700))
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
			before, err := snapshot(t.Context(), cwdForTest(t))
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
				ours = append(ours, agenthook.InstallOptions{WorkspaceDir: workspace, Executable: executable, Arguments: []string{marker}, Marker: marker, Hooks: []agenthook.Hook{{Event: event}}})
			}
			outside := agenthook.InstallOptions{Executable: executable, Arguments: []string{"outside-marker"}, Marker: "outside-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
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
					if _, err := agenthook.Uninstall(agenthook.AgentCodex, agenthook.InstallOptions{Marker: first.Marker}); err != nil {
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
			hooks, err := snapshot(t.Context(), cwdForTest(t))
			require.NoError(t, err)
			require.Len(t, hooks, 6)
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
			_, err = run(t.Context(), opts, in, out)
			require.NoError(t, err)
			if !checkOnly {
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

func TestHookSnapshotsReportsFailedWorkspaces(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SETUP_HELPER", "1")
	t.Setenv("CODEX_HOME", dir)
	testserver.InstallExecutable(t, "codex")
	first, second := filepath.Join(dir, "missing-one"), filepath.Join(dir, "missing-two")
	item := func(workspace string) entry {
		return entry{agent: agenthook.AgentCodex, item: Item{workspaceDir: workspace, Install: func(context.Context) error { return nil }}}
	}
	var out bytes.Buffer
	before := hookSnapshots(t.Context(), []entry{item(first), item(dir), item(second), item(first)}, false, &out)
	assert.Contains(t, before, dir)
	assert.NotContains(t, before, first)
	assert.NotContains(t, before, second)
	assert.Equal(t, 1, strings.Count(out.String(), fmt.Sprintf("workspace %q:", first)))
	assert.Equal(t, 1, strings.Count(out.String(), fmt.Sprintf("workspace %q:", second)))
	assert.Equal(t, 1, strings.Count(out.String(), "Open Codex and run /hooks"))
}

func TestSnapshotColdStart(t *testing.T) {
	assert.Equal(t, codexapp.ColdStartLimit, snapshotLimit)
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
	prompt, err := os.ReadFile(errOut.Name())
	require.NoError(t, err)
	assert.Contains(t, string(prompt), "Trust these 1 example hooks")
}

func cwdForTest(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	require.NoError(t, err)
	return cwd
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

func TestHookConsentFlow(t *testing.T) {
	for _, name := range []string{"failed install", "check failure", "check error", "workspace write failure", "baseline", "snapshot timeout", "mcp", "decline", "nonterminal"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			workspace := filepath.Join(dir, "workspace")
			require.NoError(t, os.Mkdir(workspace, 0o700))
			t.Chdir(dir)
			t.Setenv("CODEX_HOME", dir)
			t.Setenv("SETUP_HELPER", "1")
			t.Setenv("SETUP_HOOKS_ENABLED_WORKSPACE", workspace)
			marker := filepath.Join(dir, "marker")
			path := filepath.Join(dir, "hooks.json")
			log := filepath.Join(dir, "trust.json")
			launches := filepath.Join(dir, "launches")
			t.Setenv("SETUP_CONSENT_MARKER", marker)
			t.Setenv("SETUP_TRUST_WRITE_LOG", log)
			t.Setenv("SETUP_LAUNCHES", launches)
			if name != "workspace write failure" {
				t.Setenv("SETUP_TRUST_WRITE_SUCCESS", "1")
			}
			if name == "snapshot timeout" {
				t.Setenv("SETUP_START_DELAY", "100ms")
				previous := snapshotLimit
				snapshotLimit = 25 * time.Millisecond
				t.Cleanup(func() { snapshotLimit = previous })
			}
			if name == "baseline" {
				t.Setenv("SETUP_START_DELAY", "100ms")
			}
			executable := testserver.InstallExecutable(t, "codex")
			previous := isTerminal
			isTerminal = func(int) bool { return name != "nonterminal" }
			t.Cleanup(func() { isTerminal = previous })
			in, writer, err := os.Pipe()
			require.NoError(t, err)
			defer in.Close()
			answer := "y\n"
			if name == "decline" {
				answer = "n\n"
			}
			_, err = writer.WriteString(answer)
			require.NoError(t, err)
			require.NoError(t, writer.Close())
			out, err := os.CreateTemp(dir, "output")
			require.NoError(t, err)
			defer out.Close()

			registration := agenthook.InstallOptions{WorkspaceDir: workspace, Executable: executable, Arguments: []string{"example hook"}, Marker: "example hook", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
			item := Hooks("codex", registration)
			originalInstall, originalCheck := item.Install, item.Check
			installed, checksAfterInstall := false, 0
			item.Install = func(ctx context.Context) error {
				if err := originalInstall(ctx); err != nil {
					return err
				}
				if err := os.WriteFile(marker, []byte("installed"), 0o600); err != nil {
					return err
				}
				installed = true
				if name == "failed install" {
					return errors.New("installation failed")
				}
				return nil
			}
			item.Check = func(ctx context.Context) (Status, error) {
				status, err := originalCheck(ctx)
				if installed {
					checksAfterInstall++
					if name == "check failure" && checksAfterInstall == 1 {
						return Status{State: StateUnknown, Reason: "Codex didn't list all hooks"}, nil
					}
					if name == "check error" && checksAfterInstall == 1 {
						return Status{}, errors.New("custom check failed")
					}
					if (name == "check failure" || name == "check error") && checksAfterInstall > 1 {
						return Status{State: StateOK}, nil
					}
				}
				return status, err
			}
			if name == "check failure" || name == "check error" {
				item.workspaceDir = ""
			}
			if name == "mcp" {
				item = MCP("codex", "example", agentmcp.Server{Command: "example"})
				item.Install = func(context.Context) error { installed = true; return nil }
				item.Check = func(context.Context) (Status, error) { return Status{State: StateOK}, nil }
			}
			if name == "baseline" || name == "snapshot timeout" {
				existingConfig := `{"hooks":{"Stop":[{"hooks":[{"command":"existing"}]}`
				require.NoError(t, os.WriteFile(marker, []byte("present"), 0o600))
				require.NoError(t, os.WriteFile(path, []byte(existingConfig+`]}}`), 0o600))
				existing := codexapp.Hook{SourcePath: path, Key: path + ":stop:0:0", CurrentHash: "new", EventName: "Stop", Command: "existing", TrustStatus: "untrusted", Enabled: true}
				fresh := codexapp.Hook{SourcePath: path, Key: path + ":stop:1:0", CurrentHash: "fresh", EventName: "Stop", Command: "fresh", TrustStatus: "untrusted", Enabled: true}
				item = Item{Name: "custom hook", Install: func(context.Context) error {
					return os.WriteFile(path, []byte(existingConfig+`,{"hooks":[{"command":"fresh"}]}]}}`), 0o600)
				}, Check: func(ctx context.Context) (Status, error) {
					codexapp.ReportHooks(ctx, workspace, []codexapp.Hook{existing, fresh})
					return Status{State: StateUntrusted}, nil
				}}
			}
			report, err := run(t.Context(), Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) { return []Item{item}, nil }}, in, out)
			require.NoError(t, err)
			output, err := os.ReadFile(out.Name())
			require.NoError(t, err)
			switch name {
			case "failed install":
				assert.Equal(t, StateFailed, report.Rows[0].State)
				assert.Contains(t, report.Rows[0].Reason, "installation failed")
				assert.Empty(t, output)
			case "check failure", "check error":
				assert.Equal(t, StateOK, report.Rows[0].State)
				assert.Equal(t, 2, checksAfterInstall)
				assert.Contains(t, string(output), "Trust these 1 example hooks")
			case "workspace write failure":
				assert.Equal(t, StateUntrusted, report.Rows[0].State)
				assert.Contains(t, string(output), "Trust these 1 example hooks")
				assert.Contains(t, string(output), "write failed")
				assert.Equal(t, 1, checksAfterInstall)
			case "snapshot timeout":
				assert.Contains(t, string(output), "Could not inspect Codex hooks")
				assert.Contains(t, string(output), "Open Codex and run /hooks")
				assert.NotContains(t, string(output), "Trust these")
				_, err := os.Stat(log)
				require.ErrorIs(t, err, os.ErrNotExist)
			case "baseline":
				assert.Contains(t, string(output), "Trust these 1 example hooks")
				assert.Contains(t, string(output), `"fresh"`)
				assert.NotContains(t, string(output), "existing")
				written, err := os.ReadFile(log)
				require.NoError(t, err)
				assert.Contains(t, string(written), "fresh")
				assert.NotContains(t, string(written), ":stop:0:0")
			case "mcp":
				assert.True(t, installed)
				_, err := os.Stat(launches)
				require.ErrorIs(t, err, os.ErrNotExist)
			case "decline", "nonterminal":
				assert.Equal(t, StateUntrusted, report.Rows[0].State)
				assert.Equal(t, 1, checksAfterInstall)
				if name == "decline" {
					assert.Contains(t, string(output), "Trust these 1 example hooks")
				} else {
					assert.Empty(t, output)
				}
				_, err := os.Stat(log)
				require.ErrorIs(t, err, os.ErrNotExist)
			}
		})
	}
}

func TestApproveNewCodexHooks(t *testing.T) {
	for _, tc := range []struct {
		name               string
		oldIndex, newIndex int
		newHash            string
		wantWrite          bool
	}{
		{"duplicate inserted", 1, 0, "new", false},
		{"duplicate appended", 0, 1, "new", false},
		{"different inserted", 1, 0, "fresh", true},
		{"different appended", 0, 1, "fresh", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("CODEX_HOME", dir)
			t.Setenv("SETUP_HELPER", "1")
			marker, path, log := filepath.Join(dir, "marker"), filepath.Join(dir, "hooks.json"), filepath.Join(dir, "trust.json")
			t.Setenv("SETUP_CONSENT_MARKER", marker)
			t.Setenv("SETUP_TRUST_WRITE_LOG", log)
			t.Setenv("SETUP_TRUST_WRITE_SUCCESS", "1")
			testserver.InstallExecutable(t, "codex")
			require.NoError(t, os.WriteFile(marker, []byte("present"), 0o600))
			require.NoError(t, os.WriteFile(path, []byte(`{"hooks":{"Stop":[{"hooks":[{"command":"old"}]}]}}`), 0o600))
			old := codexapp.Hook{SourcePath: path, Key: fmt.Sprintf("%s:stop:%d:0", path, tc.oldIndex), CurrentHash: "new", Enabled: true, TrustStatus: "untrusted"}
			fresh := codexapp.Hook{SourcePath: path, Key: fmt.Sprintf("%s:stop:%d:0", path, tc.newIndex), CurrentHash: tc.newHash, Enabled: true, TrustStatus: "untrusted"}
			calls := 0
			status, err := ApproveNewCodexHooks(t.Context(), dir, func(context.Context) error { return nil }, func(ctx context.Context) (Status, error) {
				calls++
				codexapp.ReportHooks(ctx, dir, []codexapp.Hook{fresh, old})
				return Status{State: StateUntrusted}, nil
			})
			require.NoError(t, err)
			assert.Equal(t, StateUntrusted, status.State)
			data, err := os.ReadFile(log)
			if tc.wantWrite {
				require.NoError(t, err)
				assert.Contains(t, string(data), fresh.Key)
				assert.NotContains(t, string(data), old.Key)
				assert.Equal(t, 2, calls)
			} else {
				require.ErrorIs(t, err, os.ErrNotExist)
				assert.Equal(t, 1, calls)
			}
		})
	}
}

func TestApproveNewCodexHooksErrors(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	installed := false
	_, err := ApproveNewCodexHooks(t.Context(), dir, func(context.Context) error { installed = true; return nil }, nil)
	require.Error(t, err)
	assert.False(t, installed)
	t.Setenv("SETUP_HELPER", "1")
	t.Setenv("CODEX_HOME", dir)
	testserver.InstallExecutable(t, "codex")
	_, err = ApproveNewCodexHooks(t.Context(), dir, func(context.Context) error { return nil }, func(ctx context.Context) (Status, error) {
		codexapp.ReportHooks(ctx, filepath.Join(dir, "other"), nil)
		return Status{State: StateOK}, nil
	})
	require.ErrorContains(t, err, "did not report workspace")
}

func TestApproveNewCodexHooksNative(t *testing.T) {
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
	ours := agenthook.InstallOptions{Executable: executable, Arguments: []string{"our-marker"}, Marker: "our-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
	other := agenthook.InstallOptions{Executable: executable, Arguments: []string{"other-marker"}, Marker: "other-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}}
	item := Hooks("codex", ours)
	status, err := ApproveNewCodexHooks(t.Context(), dir, func(ctx context.Context) error {
		if _, err := agenthook.Install(agenthook.AgentCodex, other); err != nil {
			return err
		}
		return item.Install(ctx)
	}, item.Check)
	require.NoError(t, err)
	assert.Equal(t, StateOK, status.State)
	hooks, err := snapshot(t.Context(), dir)
	require.NoError(t, err)
	require.Len(t, hooks, 2)
	for _, hook := range hooks {
		if strings.Contains(hook.Command, "our-marker") {
			assert.Equal(t, "trusted", hook.TrustStatus)
		} else {
			assert.Contains(t, hook.Command, "other-marker")
			assert.Equal(t, "untrusted", hook.TrustStatus)
		}
	}
}

func TestApproveNewCodexHooksExecutable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("SETUP_HELPER", "1")
	marker := filepath.Join(dir, "marker")
	log := filepath.Join(dir, "trust.json")
	t.Setenv("SETUP_CONSENT_MARKER", marker)
	t.Setenv("SETUP_TRUST_WRITE_LOG", log)
	t.Setenv("SETUP_TRUST_WRITE_SUCCESS", "1")
	executable, err := os.Executable()
	require.NoError(t, err)
	item := Hooks("codex", agenthook.InstallOptions{WorkspaceDir: dir, Executable: executable, Arguments: []string{"example hook"}, Marker: "example hook", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}})
	ctx := WithCodexExecutable(t.Context(), executable)
	status, err := ApproveNewCodexHooks(ctx, dir, func(ctx context.Context) error {
		if err := item.Install(ctx); err != nil {
			return err
		}
		return os.WriteFile(marker, []byte("installed"), 0o600)
	}, item.Check)
	require.NoError(t, err)
	assert.Equal(t, StateUntrusted, status.State)
	data, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.Contains(t, string(data), "trusted_hash")
}

func TestApproveNewCodexHooksRetry(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", dir)
	t.Setenv("SETUP_HELPER", "1")
	marker, path, log := filepath.Join(dir, "marker"), filepath.Join(dir, "hooks.json"), filepath.Join(dir, "trust.json")
	t.Setenv("SETUP_CONSENT_MARKER", marker)
	t.Setenv("SETUP_TRUST_WRITE_LOG", log)
	testserver.InstallExecutable(t, "codex")
	hook := codexapp.Hook{SourcePath: path, Key: path + ":stop:0:0", CurrentHash: "new", Enabled: true, TrustStatus: "untrusted"}
	install := func(context.Context) error {
		if err := os.WriteFile(path, []byte(`{"hooks":{"Stop":[{"hooks":[{"command":"example"}]}]}}`), 0o600); err != nil {
			return err
		}
		return os.WriteFile(marker, []byte("present"), 0o600)
	}
	check := func(ctx context.Context) (Status, error) {
		codexapp.ReportHooks(ctx, dir, []codexapp.Hook{hook})
		return Status{State: StateUntrusted}, nil
	}
	_, err := ApproveNewCodexHooks(t.Context(), dir, install, check)
	require.ErrorContains(t, err, "write failed")
	require.NoError(t, os.Remove(log))
	status, err := ApproveNewCodexHooks(t.Context(), dir, install, check)
	require.NoError(t, err)
	assert.Equal(t, StateUntrusted, status.State)
	_, err = os.Stat(log)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestApproveNewCodexHooksExecution(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX hook fixture")
	}
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("Codex CLI is required for native conformance")
	}
	dir := t.TempDir()
	for _, key := range []string{"HOME", "CODEX_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, dir)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("CODEX_API_KEY", "test-key")
	t.Chdir(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("model_provider = \"test\"\n[model_providers.test]\nname = \"test\"\nbase_url = \"http://127.0.0.1:1/v1\"\nenv_key = \"CODEX_API_KEY\"\nwire_api = \"responses\"\nrequest_max_retries = 0\nstream_max_retries = 0\n[features]\nplugins = false\n"), 0o600))
	marker := filepath.Join(dir, "ran")
	script := filepath.Join(dir, "hook")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\nprintf ran > \"$HOOK_MARKER\"\n"), 0o700))
	t.Setenv("HOOK_MARKER", marker)
	item := Hooks("codex", agenthook.InstallOptions{Executable: script, Arguments: []string{"owned-marker"}, Marker: "owned-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventSessionStart}}})
	status, err := ApproveNewCodexHooks(t.Context(), dir, item.Install, item.Check)
	require.NoError(t, err)
	require.Equal(t, StateOK, status.State)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "codex", "exec", "--skip-git-repo-check", "--ephemeral", "test")
	output, _ := cmd.CombinedOutput()
	data, err := os.ReadFile(marker)
	require.NoError(t, err, "Codex output: %s", output)
	assert.Equal(t, "ran", string(data))
}

func TestApproveNewCodexHooksHandEdited(t *testing.T) {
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
	item := Hooks("codex", agenthook.InstallOptions{Executable: executable, Arguments: []string{"owned-marker"}, Marker: "owned-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventStop}}})
	require.NoError(t, item.Install(t.Context()))
	path := filepath.Join(dir, "hooks.json")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	edited := strings.Replace(string(data), "owned-marker", "owned-marker --manual", 1)
	require.NotEqual(t, string(data), edited)
	require.NoError(t, os.WriteFile(path, []byte(edited), 0o600))
	before, err := snapshot(t.Context(), dir)
	require.NoError(t, err)
	require.Len(t, before, 1)
	status, err := ApproveNewCodexHooks(t.Context(), dir, func(context.Context) error { return nil }, item.Check)
	require.NoError(t, err)
	assert.NotEqual(t, StateOK, status.State)
	after, err := snapshot(t.Context(), dir)
	require.NoError(t, err)
	require.Len(t, after, 1)
	assert.Equal(t, before[0].TrustStatus, after[0].TrustStatus)
	assert.NotEqual(t, "trusted", after[0].TrustStatus)
}
