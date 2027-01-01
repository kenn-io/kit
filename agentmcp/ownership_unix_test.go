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
	t.Setenv("CLAUDE_CONFIG_DIR", linkDir)
	target := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
	link := filepath.Join(linkDir, ".claude.json")
	require.NoError(t, os.Symlink(target, link))
	_, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{Command: "app"}})
	require.NoError(t, err)
	before, err := os.ReadFile(target)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(linkDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(linkDir, 0o700) })
	_, err = agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{Command: "new-app"}})
	require.ErrorContains(t, err, "ownership")
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, before, data)
}

func TestFailedUpdateDoesNotClaimUnwrittenVersion(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	linkDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", linkDir)
	targetDir := t.TempDir()
	target := filepath.Join(targetDir, "config.json")
	link := filepath.Join(linkDir, ".claude.json")
	require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
	require.NoError(t, os.Symlink(target, link))
	opts := agentmcp.InstallOptions{Name: "example", Server: agentmcp.Server{Command: "v1"}}
	_, err := agentmcp.Install(agentmcp.AgentClaude, opts)
	require.NoError(t, err)
	before, err := os.ReadFile(sidecarPath(link))
	require.NoError(t, err)
	require.NoError(t, os.Chmod(targetDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(targetDir, 0o700) })
	opts.Server.Command = "v2"
	_, err = agentmcp.Install(agentmcp.AgentClaude, opts)
	require.Error(t, err)
	after, err := os.ReadFile(sidecarPath(link))
	require.NoError(t, err)
	assert.Equal(t, before, after, "failed unpublished write must restore the sidecar")
	require.NoError(t, os.Chmod(targetDir, 0o700))
	require.NoError(t, os.WriteFile(target, []byte(`{"mcpServers":{"example":{"type":"stdio","command":"v2"}}}`), 0o600))
	opts.Server.Command = "v3"
	_, err = agentmcp.Install(agentmcp.AgentClaude, opts)
	assert.ErrorIs(t, err, agentmcp.ErrForeignServer)
}

func TestSymlinkedSidecarRefused(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	outside := filepath.Join(t.TempDir(), "outside.json")
	require.NoError(t, os.WriteFile(outside, []byte(`{"version":1,"owned":{}}`), 0o600))
	require.NoError(t, os.WriteFile(path, []byte(`{"mcpServers":{"example":{"type":"stdio","command":"app"}}}`), 0o600))
	require.NoError(t, os.Symlink(outside, sidecarPath(path)))

	_, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{ConfigPath: path, Name: "example", Server: agentmcp.Server{Command: "app"}})
	require.ErrorContains(t, err, "ownership")
	data, err := os.ReadFile(outside)
	require.NoError(t, err)
	assert.Equal(t, `{"version":1,"owned":{}}`, string(data))
}
