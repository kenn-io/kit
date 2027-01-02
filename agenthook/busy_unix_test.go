//go:build unix

package agenthook

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/atomicfile"
)

func TestInstallAndUninstallAllowInPlaceOnBusy(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "settings.json")
	require.NoError(os.WriteFile(configPath, []byte(`{"theme":"dark"}`+"\n"), 0o600))

	orig := writeAtomicFile
	writeAtomicFile = func(path string, data []byte, opts ...atomicfile.Option) error {
		if path == configPath {
			return &os.LinkError{Op: "rename", Old: path + ".tmp", New: path, Err: syscall.EBUSY}
		}
		return orig(path, data, opts...)
	}
	t.Cleanup(func() { writeAtomicFile = orig })

	baseOpts := InstallOptions{
		ConfigPath: configPath,
		Command:    "myapp hook --marker=myapp-hook",
		Marker:     "myapp-hook",
		Hooks:      []Hook{{Event: EventStop}},
	}

	// Default fails closed on EBUSY and leaves config + sidecar clean.
	_, err := Install(AgentClaude, baseOpts)
	require.ErrorIs(err, syscall.EBUSY)
	got, err := os.ReadFile(configPath)
	require.NoError(err)
	assert.Equal(t, `{"theme":"dark"}`+"\n", string(got))
	assert.NoFileExists(t, ownershipPath(configPath))

	// Opt-in in-place fallback succeeds for Install.
	opts := baseOpts
	opts.AllowInPlaceOnBusy = true
	res, err := Install(AgentClaude, opts)
	require.NoError(err)
	assert.True(t, res.Changed)
	got, err = os.ReadFile(configPath)
	require.NoError(err)
	assert.Contains(t, string(got), "myapp-hook")
	assert.Contains(t, string(got), `"theme"`)
	assert.FileExists(t, ownershipPath(configPath))

	// Opt-in in-place fallback succeeds for Uninstall too.
	unres, err := Uninstall(AgentClaude, opts)
	require.NoError(err)
	assert.True(t, unres.Changed)
	got, err = os.ReadFile(configPath)
	require.NoError(err)
	assert.NotContains(t, string(got), "myapp-hook")
	assert.Contains(t, string(got), `"theme"`)
	assert.NoFileExists(t, ownershipPath(configPath))
}

func TestInstallAllowInPlaceOnBusyRejectsNonRenameEBUSYAndRetargetedParent(t *testing.T) {
	t.Run("non-rename EBUSY does not fall back in place", func(t *testing.T) {
		require := require.New(t)
		dir := t.TempDir()
		configPath := filepath.Join(dir, "settings.json")
		require.NoError(os.WriteFile(configPath, []byte(`{"theme":"dark"}`+"\n"), 0o600))

		orig := writeAtomicFile
		writeAtomicFile = func(path string, data []byte, opts ...atomicfile.Option) error {
			if path == configPath {
				return &os.PathError{Op: "sync", Path: path, Err: syscall.EBUSY}
			}
			return orig(path, data, opts...)
		}
		t.Cleanup(func() { writeAtomicFile = orig })

		_, err := Install(AgentClaude, InstallOptions{
			ConfigPath:         configPath,
			Command:            "myapp hook --marker=myapp-hook",
			Marker:             "myapp-hook",
			Hooks:              []Hook{{Event: EventStop}},
			AllowInPlaceOnBusy: true,
		})
		require.ErrorIs(err, syscall.EBUSY)
		got, err := os.ReadFile(configPath)
		require.NoError(err)
		assert.Equal(t, `{"theme":"dark"}`+"\n", string(got))
	})

	t.Run("retargeted parent symlink during EBUSY is refused", func(t *testing.T) {
		require := require.New(t)
		root := t.TempDir()
		dirA := filepath.Join(root, "a")
		dirB := filepath.Join(root, "b")
		require.NoError(os.MkdirAll(dirA, 0o700))
		require.NoError(os.MkdirAll(dirB, 0o700))
		require.NoError(os.WriteFile(filepath.Join(dirA, "settings.json"), []byte(`{"from":"a"}`+"\n"), 0o600))
		require.NoError(os.WriteFile(filepath.Join(dirB, "settings.json"), []byte(`{"from":"b"}`+"\n"), 0o600))
		parentLink := filepath.Join(root, "current")
		require.NoError(os.Symlink(dirA, parentLink))
		configPath := filepath.Join(parentLink, "settings.json")

		orig := writeAtomicFile
		writeAtomicFile = func(path string, data []byte, opts ...atomicfile.Option) error {
			if path == configPath {
				// Retarget parent symlink before returning rename EBUSY.
				require.NoError(os.Remove(parentLink))
				require.NoError(os.Symlink(dirB, parentLink))
				return &os.LinkError{Op: "rename", Old: path + ".tmp", New: path, Err: syscall.EBUSY}
			}
			return orig(path, data, opts...)
		}
		t.Cleanup(func() { writeAtomicFile = orig })

		_, err := Install(AgentClaude, InstallOptions{
			ConfigPath:         configPath,
			Command:            "myapp hook --marker=myapp-hook",
			Marker:             "myapp-hook",
			Hooks:              []Hook{{Event: EventStop}},
			AllowInPlaceOnBusy: true,
		})
		require.ErrorContains(err, "changed identity")
		gotB, err := os.ReadFile(filepath.Join(dirB, "settings.json"))
		require.NoError(err)
		assert.Equal(t, `{"from":"b"}`+"\n", string(gotB))
	})
}
