package installscript_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/installscript"
)

func powershell(t *testing.T, settings string) *exec.Cmd {
	t.Helper()
	_, script, err := installscript.Render([]byte(settings))
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "install.ps1")
	require.NoError(t, os.WriteFile(path, script, 0o600))
	return exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path)
}

func TestPowerShellUpgrade(t *testing.T) {
	f := fixture(t, true)
	f.upgrade(t, func() *exec.Cmd { return powershell(t, allOptions) })
}

func TestPowerShellClash(t *testing.T) {
	f := fixture(t, true)
	f.clash(t, powershell(t, sample))
}
