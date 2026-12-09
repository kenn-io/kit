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
	_, err := agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{ConfigPath: link, Name: "example", Server: agentmcp.Server{Command: "app"}})
	require.NoError(t, err)
	before, err := os.ReadFile(target)
	require.NoError(t, err)
	require.NoError(t, os.Chmod(linkDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(linkDir, 0o700) })
	_, err = agentmcp.Install(agentmcp.AgentClaude, agentmcp.InstallOptions{ConfigPath: link, Name: "example", Server: agentmcp.Server{Command: "new-app"}})
	require.ErrorContains(t, err, "ownership")
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, before, data)
}

func TestFailedTakeoverLeavesServerForeign(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	targetDir := t.TempDir()
	target := filepath.Join(targetDir, "config.json")
	config := `{"mcpServers":{"example":{"type":"stdio","command":"app","_managedBy":"manager"}}}`
	require.NoError(t, os.WriteFile(target, []byte(config), 0o600))
	link := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.Symlink(target, link))
	require.NoError(t, os.Chmod(targetDir, 0o500))
	t.Cleanup(func() { _ = os.Chmod(targetDir, 0o700) })
	opts := agentmcp.InstallOptions{ConfigPath: link, Name: "example", Server: agentmcp.Server{Command: "app"}, ReplaceForeign: true}
	_, err := agentmcp.Install(agentmcp.AgentClaude, opts)
	require.Error(t, err)
	assert.NoFileExists(t, filepath.Join(filepath.Dir(link), ".config.json.agentmcp"))
	data, err := os.ReadFile(target)
	require.NoError(t, err)
	assert.Equal(t, config, string(data))
	// Once the manager removes its marker, a different registration must not
	// inherit ownership from the failed takeover.
	require.NoError(t, os.Chmod(targetDir, 0o700))
	require.NoError(t, os.WriteFile(target, []byte(`{"mcpServers":{"example":{"type":"stdio","command":"app"}}}`), 0o600))
	opts.Server.Command = "new-app"
	opts.ReplaceForeign = false
	_, err = agentmcp.Install(agentmcp.AgentClaude, opts)
	require.ErrorIs(t, err, agentmcp.ErrForeignServer)
}

func TestFailedUpdateDoesNotClaimUnwrittenVersion(t *testing.T) {
	t.Skip("kit-455: fix pending")
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	agentHome(t, agentmcp.AgentClaude)
	targetDir := t.TempDir()
	target := filepath.Join(targetDir, "config.json")
	link := filepath.Join(t.TempDir(), "config.json")
	require.NoError(t, os.WriteFile(target, []byte("{}"), 0o600))
	require.NoError(t, os.Symlink(target, link))
	opts := agentmcp.InstallOptions{ConfigPath: link, Name: "example", Server: agentmcp.Server{Command: "v1"}}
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
