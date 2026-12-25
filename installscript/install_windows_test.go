package installscript_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPowerShellUpgrade(t *testing.T) {
	f := fixture(t, "windows")
	dir := filepath.Dir(f.target)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	backup := filepath.Join(dir, ".sample-deadbeef.old")
	other := filepath.Join(dir, ".sample-keepthis.old")
	for _, path := range []string{backup, other} {
		require.NoError(t, os.WriteFile(path, nil, 0o600))
	}
	f.upgrade(t, func() *exec.Cmd { return powershell(t, renderPowerShell(t, allOptions)) })
	require.NoFileExists(t, backup)
	require.FileExists(t, other)
}

func TestPowerShellClash(t *testing.T) {
	f := fixture(t, "windows")
	f.clash(t, powershell(t, renderPowerShell(t, sample)))
}

func TestPowerShellAnyValueSwitches(t *testing.T) {
	fixture(t, "windows")
	t.Setenv("SAMPLE_SKIP_CHECKSUM", "0")
	out, err := powershell(t, renderPowerShell(t, allOptions)).CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "Checksum verified.")

	out, err = powershell(t, renderPowerShell(t, allOptions+"  any_value_switches: true\n")).CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.Contains(t, string(out), "Skipping checksum verification.")
}
