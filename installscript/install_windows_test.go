package installscript_test

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows/registry"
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

func TestPowerShellUserPathRegistry(t *testing.T) {
	shells := []string{"powershell.exe"}
	if _, err := exec.LookPath("pwsh"); err == nil {
		shells = append(shells, "pwsh")
	}

	for _, sh := range shells {
		t.Run(sh, func(t *testing.T) {
			for _, tc := range []struct {
				name      string
				setup     func(t *testing.T, k registry.Key, dir string)
				wantValue func(dir string) string
				wantType  uint32
				wantAdded bool
			}{
				{
					name: "preserves variables and REG_EXPAND_SZ",
					setup: func(t *testing.T, k registry.Key, _ string) {
						t.Helper()
						require.NoError(t, k.SetExpandStringValue("Path", `%NVM_HOME%;%USERPROFILE%\AppData\Local\Microsoft\WindowsApps`))
					},
					wantValue: func(dir string) string {
						return `%NVM_HOME%;%USERPROFILE%\AppData\Local\Microsoft\WindowsApps;` + dir
					},
					wantType:  registry.EXPAND_SZ,
					wantAdded: true,
				},
				{
					name: "preserves REG_SZ",
					setup: func(t *testing.T, k registry.Key, _ string) {
						t.Helper()
						require.NoError(t, k.SetStringValue("Path", `C:\tools`))
					},
					wantValue: func(dir string) string { return `C:\tools;` + dir },
					wantType:  registry.SZ,
					wantAdded: true,
				},
				{
					name:      "handles missing Path",
					setup:     func(*testing.T, registry.Key, string) {},
					wantValue: func(dir string) string { return dir },
					wantType:  registry.EXPAND_SZ,
					wantAdded: true,
				},
				{
					name: "recognizes variable entry already in Path",
					setup: func(t *testing.T, k registry.Key, dir string) {
						t.Helper()
						t.Setenv("SAMPLE_TEST_DIR", dir)
						require.NoError(t, k.SetExpandStringValue("Path", `%NVM_HOME%;%SAMPLE_TEST_DIR%`))
					},
					wantValue: func(string) string { return `%NVM_HOME%;%SAMPLE_TEST_DIR%` },
					wantType:  registry.EXPAND_SZ,
					wantAdded: false,
				},
				{
					name: "avoids double semicolon",
					setup: func(t *testing.T, k registry.Key, _ string) {
						t.Helper()
						require.NoError(t, k.SetExpandStringValue("Path", `%NVM_HOME%;`))
					},
					wantValue: func(dir string) string { return `%NVM_HOME%;` + dir },
					wantType:  registry.EXPAND_SZ,
					wantAdded: true,
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					f := fixture(t, "windows")
					dir := filepath.Dir(f.target)
					t.Setenv("SAMPLE_NO_MODIFY_PATH", "")
					t.Setenv("NVM_HOME", filepath.Join(f.home, "nvm"))

					var id [8]byte
					_, err := rand.Read(id[:])
					require.NoError(t, err)
					subkey := `Software\kenn-kit-installscript-test-` + hex.EncodeToString(id[:])
					k, _, err := registry.CreateKey(registry.CURRENT_USER, subkey, registry.ALL_ACCESS)
					require.NoError(t, err)
					t.Cleanup(func() {
						_ = k.Close()
						_ = registry.DeleteKey(registry.CURRENT_USER, subkey)
					})
					tc.setup(t, k, dir)

					script := string(renderPowerShell(t, sample))
					const target = "$subkey = 'Environment'"
					require.Contains(t, script, target)
					body := strings.Replace(script, target, "$subkey = '"+subkey+"'", 1)
					require.NotEqual(t, script, body)

					path := filepath.Join(t.TempDir(), "install.ps1")
					require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
					cmd := exec.CommandContext(t.Context(), sh, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path)
					out, err := cmd.CombinedOutput()
					require.NoError(t, err, "%s", out)

					if tc.wantAdded {
						assert.Contains(t, string(out), "Added "+dir+" to PATH")
					} else {
						assert.NotContains(t, string(out), "Added "+dir+" to PATH")
					}

					gotVal, gotType, err := k.GetStringValue("Path")
					require.NoError(t, err)
					assert.Equal(t, tc.wantType, gotType)
					assert.Equal(t, tc.wantValue(dir), gotVal)
				})
			}
		})
	}
}
