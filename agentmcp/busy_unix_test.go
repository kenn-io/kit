//go:build unix

package agentmcp

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/atomicfile"
)

func TestInstallAllowInPlaceOnBusy(t *testing.T) {
	t.Run("default fails closed and opt-in updates in place", func(t *testing.T) {
		require := require.New(t)
		dir := t.TempDir()
		configPath := filepath.Join(dir, "config.json")
		require.NoError(os.WriteFile(configPath, []byte(`{"existing":true}`+"\n"), 0o600))

		busyWrite := func(path string, data []byte, opts ...atomicfile.Option) error {
			if path == configPath {
				return &os.LinkError{Op: "rename", Old: path + ".tmp", New: path, Err: syscall.EBUSY}
			}
			return atomicfile.WriteFile(path, data, opts...)
		}

		opts := InstallOptions{
			ConfigPath: configPath,
			Name:       "example",
			Server:     Server{Command: "v1"},
		}

		_, err := install(AgentClaude, opts, busyWrite)
		require.ErrorIs(err, syscall.EBUSY)
		got, err := os.ReadFile(configPath)
		require.NoError(err)
		assert.Equal(t, `{"existing":true}`+"\n", string(got))
		assert.NoFileExists(t, ownershipPath(configPath))

		opts.AllowInPlaceOnBusy = true
		res, err := install(AgentClaude, opts, busyWrite)
		require.NoError(err)
		assert.True(t, res.Changed)
		got, err = os.ReadFile(configPath)
		require.NoError(err)
		assert.Contains(t, string(got), `"v1"`)
		assert.FileExists(t, ownershipPath(configPath))
	})

	t.Run("literal credential validates private file before in-place write", func(t *testing.T) {
		require := require.New(t)
		dir := t.TempDir()
		require.NoError(os.Chmod(dir, 0o700))
		configPath := filepath.Join(dir, "config.json")
		require.NoError(os.WriteFile(configPath, []byte(`{"existing":true}`+"\n"), 0o644))
		require.NoError(os.Chmod(configPath, 0o644))

		busyWrite := func(path string, data []byte, opts ...atomicfile.Option) error {
			if path == configPath {
				return &os.LinkError{Op: "rename", Old: path + ".tmp", New: path, Err: syscall.EBUSY}
			}
			return atomicfile.WriteFile(path, data, opts...)
		}

		opts := InstallOptions{
			ConfigPath:         configPath,
			Name:               "example",
			Server:             Server{URL: "https://example.test/mcp", Headers: map[string]string{"Authorization": "Bearer topsecret"}},
			AllowInPlaceOnBusy: true,
		}

		// Non-private 0644 file must be rejected without modifying it.
		_, err := install(AgentClaude, opts, busyWrite)
		require.Error(err)
		got, err := os.ReadFile(configPath)
		require.NoError(err)
		assert.Equal(t, `{"existing":true}`+"\n", string(got))

		// Once 0600, in-place write succeeds.
		require.NoError(os.Chmod(configPath, 0o600))
		res, err := install(AgentClaude, opts, busyWrite)
		require.NoError(err)
		assert.True(t, res.Changed)
		got, err = os.ReadFile(configPath)
		require.NoError(err)
		assert.Contains(t, string(got), "Bearer topsecret")
	})
}
