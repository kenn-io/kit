package agenthook

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAdoptionPreservesForeignCompoundQuotedMarker(t *testing.T) {
	const command = `old mar"ker"; other`
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"old mar\"ker\"; other"}`)
	before, err := os.ReadFile(path)
	require.NoError(t, err)
	opts := InstallOptions{ConfigPath: path, Command: "new marker", Marker: "marker", Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true}

	result, err := Install(AgentClaude, opts)

	require.ErrorIs(t, err, ErrForeignHook)
	assert.False(t, result.Changed)
	assert.Equal(t, []ForeignHook{{Event: "SessionStart", Command: command}}, result.Foreign)
	after, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, before, after)
}
