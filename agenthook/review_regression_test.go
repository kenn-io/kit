package agenthook

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestForeignPOSIXDiagnosticOmitsUnrelatedWindowsCommand(t *testing.T) {
	path := writeForeignClaudeConfig(t, `{"type":"command","command":"/other `+testMarker+`","commandWindows":"unrelated.exe"}`)
	opts := claudeOptions(path)
	result, err := Install(AgentClaude, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	foreign := ForeignHook{Event: "SessionStart", Command: "/other " + testMarker}
	assert.Equal(t, []ForeignHook{foreign}, result.Foreign)
	assert.Equal(t, `SessionStart "/other `+testMarker+`"`, result.Foreign[0].String())
}

func TestCursorAdoptionPreservesForeignCompoundQuotedMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "hooks.json")
	before := []byte(`{"version":1,"hooks":{"sessionStart":[{"command":"/old/tool marker"},{"command":"other mar\"ker\"; another"}]}}`)
	require.NoError(t, os.WriteFile(path, before, 0o600))
	opts := InstallOptions{ConfigPath: path, Command: "/new/tool marker", Marker: "marker", Hooks: []Hook{{Event: EventSessionStart}}, AdoptMatchingArguments: true}
	result, err := Install(AgentCursor, opts)
	require.ErrorIs(t, err, ErrForeignHook)
	assert.False(t, result.Changed)
	after, readErr := os.ReadFile(path)
	require.NoError(t, readErr)
	assert.Equal(t, before, after)
}
