//go:build unix

package agentmcp_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agentmcp"
)

// TestUnwritableRecordLeavesConfig writes the record before the config, so a
// sidecar directory that refuses it leaves the linked config untouched.
func TestUnwritableRecordLeavesConfig(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	linkDir := t.TempDir()
	target := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
	link := filepath.Join(linkDir, "config.json")
	require.NoError(t, os.Symlink(target, link))
	require.NoError(t, os.Chmod(linkDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(linkDir, 0o700) })
	_, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{ConfigPath: link, Name: "example", Server: agentmcp.Server{Command: "app"}})
	require.ErrorContains(t, err, "ownership")
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, "{}", string(data))
}
