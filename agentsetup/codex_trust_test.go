package agentsetup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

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
	assert.Equal(t, []codexapp.Hook{newHook}, written([]codexapp.Hook{old}, []codexapp.Hook{shifted, newHook, project, disabled, trusted}))
	project.CurrentHash = newHook.CurrentHash
	assert.Equal(t, []codexapp.Hook{newHook}, written([]codexapp.Hook{project}, []codexapp.Hook{project, newHook}))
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
		assert.Equal(t, tc.want, confirmHooks(strings.NewReader(tc.input), &out, "example setup", hooks))
		assert.Contains(t, out.String(), `Stop: "echo test"`)
	}
	out, err := os.CreateTemp(t.TempDir(), "closed")
	require.NoError(t, err)
	require.NoError(t, out.Close())
	assert.False(t, confirmHooks(strings.NewReader("y\n"), out, "example setup", hooks))
}

func TestTrustCodexConformance(t *testing.T) {
	if _, err := exec.LookPath("codex"); err != nil {
		t.Skip("Codex CLI is required for native conformance")
	}
	for _, tc := range []struct {
		name, answer      string
		terminal, trusted bool
	}{
		{"yes", "yes\n", true, true}, {"no", "n\n", true, false}, {"blank", "\n", true, false}, {"eof", "", true, false}, {"nonterminal", "y\n", false, false},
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
			ours := agenthook.InstallOptions{Executable: executable, Arguments: []string{"our-marker"}, Marker: "our-marker", Hooks: []agenthook.Hook{{Event: agenthook.EventSessionStart}, {Event: agenthook.EventStop}, {Event: agenthook.EventSessionEnd}}}
			in, err := os.CreateTemp(dir, "input")
			require.NoError(t, err)
			defer in.Close()
			_, err = in.WriteString(tc.answer)
			require.NoError(t, err)
			_, err = in.Seek(0, 0)
			require.NoError(t, err)
			out, err := os.CreateTemp(dir, "output")
			require.NoError(t, err)
			defer out.Close()
			previous := isTerminal
			isTerminal = func(int) bool { return tc.terminal }
			t.Cleanup(func() { isTerminal = previous })
			opts := Options{Agents: []string{"codex"}, SetupCommand: "example agent setup", Items: func(string) ([]Item, error) {
				return []Item{{Name: "hooks", Install: func(_ context.Context) error { _, err := agenthook.Install(agenthook.AgentCodex, ours); return err }, Check: func(_ context.Context) (Status, error) { return Status{State: StateOK}, nil }}}, nil
			}}
			_, err = run(t.Context(), opts, in, out)
			require.NoError(t, err)
			output, err := os.ReadFile(out.Name())
			require.NoError(t, err)
			if tc.terminal {
				assert.Contains(t, string(output), "Trust these 3 example hooks in Codex? [y/N]")
				assert.Contains(t, string(output), "our-marker")
				assert.NotContains(t, string(output), "other-marker")
			} else {
				assert.Empty(t, output)
			}
			hooks, err := snapshot(t.Context())
			require.NoError(t, err)
			require.Len(t, hooks, 4)
			for _, hook := range hooks {
				if strings.Contains(hook.Command, "other-marker") {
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

func TestCodexConsentInstallAndWriteErrors(t *testing.T) {
	for _, partial := range []bool{true, false} {
		t.Run(fmt.Sprint("partial=", partial), func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("SETUP_HELPER", "1")
			marker := filepath.Join(dir, "installed")
			t.Setenv("SETUP_CONSENT_MARKER", marker)
			testserver.InstallExecutable(t, "codex")
			previous := isTerminal
			isTerminal = func(int) bool { return true }
			t.Cleanup(func() { isTerminal = previous })
			in, err := os.CreateTemp(dir, "input")
			require.NoError(t, err)
			defer in.Close()
			_, err = in.WriteString("y\n")
			require.NoError(t, err)
			_, err = in.Seek(0, 0)
			require.NoError(t, err)
			out, err := os.CreateTemp(dir, "output")
			require.NoError(t, err)
			defer out.Close()
			opts := Options{Agents: []string{"codex"}, SetupCommand: "example setup", Items: func(string) ([]Item, error) {
				return []Item{{Name: "hooks", Install: func(context.Context) error {
					if err := os.WriteFile(marker, []byte("installed"), 0o600); err != nil {
						return err
					}
					if partial {
						return errors.New("installation failed")
					}
					return nil
				}, Check: func(context.Context) (Status, error) {
					return Status{State: StateUntrusted, NextStep: "Review in Codex"}, nil
				}}}, nil
			}}
			report, err := run(t.Context(), opts, in, out)
			output, readErr := os.ReadFile(out.Name())
			require.NoError(t, readErr)
			if partial {
				require.NoError(t, err)
				assert.Empty(t, output)
				assert.Equal(t, StateFailed, report.Rows[0].State)
			} else {
				require.ErrorContains(t, err, "write failed")
				assert.Contains(t, string(output), "Trust these 1 example hooks")
				assert.Equal(t, StateUntrusted, report.Rows[0].State)
			}
		})
	}
}
