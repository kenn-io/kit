package agentmcp

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/atomicfile"
)

// TestFingerprintGolden pins the record encoding: a change needs a new
// sidecar version, or existing records stop matching.
func TestFingerprintGolden(t *testing.T) {
	entry := map[string]any{"command": "app", "args": []any{"serve"}}
	got, err := fingerprint(AgentCodex, entry)
	require.NoError(t, err)
	assert.Equal(t, "b6618f515edad9446e28855e96162dff9fc9ad281482d794dae8ad011ca1819e", got)
	// Empty args are the same registration.
	entry["args"] = []any{}
	empty, err := fingerprint(AgentCodex, entry)
	require.NoError(t, err)
	bare, err := fingerprint(AgentCodex, map[string]any{"command": "app"})
	require.NoError(t, err)
	assert.Equal(t, bare, empty)
	// Whole-entry fingerprints also normalize empty env.
	wholeEmpty, err := fingerprint(AgentGemini, map[string]any{"command": "app", "env": map[string]any{}})
	require.NoError(t, err)
	wholeBare, err := fingerprint(AgentGemini, map[string]any{"command": "app"})
	require.NoError(t, err)
	assert.Equal(t, wholeBare, wholeEmpty)
	// Agents whose entries are replaced whole hash every setting.
	whole, err := fingerprint(AgentGemini, map[string]any{"command": "app", "enabled": false})
	require.NoError(t, err)
	assert.Equal(t, "059e137f411a82d53a24eef188460aecb7c8a7f7601734d23e34c7c5ebb4e776", whole)
	assert.NotEqual(t, bare, whole)
}

func TestNewRecordStateLeavesTakeoverRecordUnchanged(t *testing.T) {
	for _, records := range []map[string][]string{{}, {"example": {}}, {"example": {"older"}}} {
		state := newRecordState("sidecar", records, "example", "", "new", true)
		assert.Equal(t, state.before, state.interim)
	}
}

func TestFreshInstallKilledAfterConfigWriteKeepsOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "config.json")
	type simulatedKill struct{}
	var writeOrder []string
	killAfterConfig := func(target string, data []byte, opts ...atomicfile.Option) error {
		writeOrder = append(writeOrder, target)
		if err := atomicfile.WriteFile(target, data, opts...); err != nil {
			return err
		}
		if target == path {
			// Abort immediately after the config becomes visible so no
			// post-write recovery or finalization code in install runs.
			panic(simulatedKill{})
		}
		return nil
	}

	opts := InstallOptions{ConfigPath: path, Name: "example", Server: Server{Command: "v1"}}
	killed := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				if _, ok := r.(simulatedKill); ok {
					killed = true
					return
				}
				panic(r)
			}
		}()
		_, _ = install(AgentClaude, opts, killAfterConfig)
	}()
	require.True(t, killed)
	require.Equal(t, []string{ownershipPath(path), path}, writeOrder, "sidecar must be written before the config with no post-write finalization")

	// A follow-up install with a new command owns the entry and updates it
	// without requiring ReplaceForeign.
	next, err := Install(AgentClaude, InstallOptions{ConfigPath: path, Name: "example", Server: Server{Command: "v2"}})
	require.NoError(t, err)
	assert.True(t, next.Changed)
	assert.Contains(t, string(next.Data), `"v2"`)
}

func TestPublishedTakeoverFinalizesSidecar(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	_, err := Install(AgentClaude, InstallOptions{ConfigPath: path, Name: "example", Server: Server{Command: "v1"}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{"example":{"type":"stdio","command":"foreign"}}}`), 0o600))

	failingWrite := func(target string, data []byte, opts ...atomicfile.Option) error {
		if err := atomicfile.WriteFile(target, data, opts...); err != nil {
			return err
		}
		if target == path {
			return fmt.Errorf("injected sync failure: %w", atomicfile.ErrPublished)
		}
		return nil
	}

	opts := InstallOptions{ConfigPath: path, Name: "example", Server: Server{Command: "v2"}, ReplaceForeign: true}
	result, err := install(AgentClaude, opts, failingWrite)
	require.ErrorIs(t, err, atomicfile.ErrPublished)
	assert.True(t, result.Changed)

	// The sidecar recorded v2 even though the config write returned ErrPublished,
	// so a follow-up update owns the server without another --replace.
	next, err := Install(AgentClaude, InstallOptions{ConfigPath: path, Name: "example", Server: Server{Command: "v3"}})
	require.NoError(t, err)
	assert.True(t, next.Changed)
}
