package agentmcp

import (
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFingerprintGolden pins the record encoding: a change needs a new
// sidecar version, or existing records stop matching.
func TestFingerprintGolden(t *testing.T) {
	entry := map[string]any{"command": "app", "args": []any{"serve"}, "env": map[string]any{"APP": "1"}, "enabled": false, "tools": map[string]any{}}
	got, err := fingerprint(AgentCodex, entry)
	require.NoError(t, err)
	assert.Equal(t, "a197bed8b6271a52c09c33d85c912cee61ca3a4a65463f83e8a41a4467b32d89", got)
	// Empty args and env are the same registration.
	entry["args"], entry["env"] = []any{}, map[string]any{}
	empty, err := fingerprint(AgentCodex, entry)
	require.NoError(t, err)
	bare, err := fingerprint(AgentCodex, map[string]any{"command": "app"})
	require.NoError(t, err)
	assert.Equal(t, bare, empty)
	// Agents whose entries are replaced whole hash every setting.
	whole, err := fingerprint(AgentGemini, map[string]any{"command": "app", "enabled": false})
	require.NoError(t, err)
	assert.NotEqual(t, bare, whole)
}

// TestReplacedKeysCoverRegistrations checks that every value an install
// writes for a merging agent is one the fingerprint covers.
func TestReplacedKeysCoverRegistrations(t *testing.T) {
	for _, agent := range []Agent{AgentClaude, AgentCodex} {
		for _, server := range []Server{
			{Command: "app", Args: []string{"serve"}, Env: map[string]string{"APP": "1"}},
			{URL: "https://example.com/mcp", Headers: map[string]string{"X-App": "1"}},
			{URL: "https://example.com/mcp", BearerTokenEnvVar: "TOKEN"},
			{URL: "https://example.com/mcp", Transport: TransportSSE},
		} {
			entry, err := server.native(agent)
			if agent == AgentCodex && server.Transport == TransportSSE {
				require.Error(t, err)
				continue
			}
			require.NoError(t, err)
			for _, key := range slices.Sorted(maps.Keys(entry)) {
				assert.Contains(t, replacedKeys, key, "%s writes %s", agent, key)
			}
		}
	}
}
