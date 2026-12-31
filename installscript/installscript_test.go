package installscript_test

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/hometest"
	"go.kenn.io/kit/installscript"
)

const sample = `name: sample
repo: example/sample
url: https://example.org
next_steps: "Try 'sample' with $HOME"
pinned_release: true
`

const allOptions = sample + `archive_extras: true
failure_hint: Try the package manager
unix:
  checksum: skippable
  user_only: true
  git_bash: true
  arm: true
  verify: test -x "$program"
  fallback: echo fallback
windows:
  skip_checksum: true
  arm64_emulation: true
  clean_short_backups: true
  local_app_data: true
  verify: if (!(Test-Path $source)) { throw 'missing executable' }
  after_upgrade: Restart sample
`

func TestRender(t *testing.T) {
	_, _, err := installscript.Render([]byte(sample + "unix: {checksumm: none}"))
	require.ErrorContains(t, err, "checksumm")
	_, _, err = installscript.Render([]byte("name: sample\nrepo: example/sample\n"))
	require.ErrorContains(t, err, "url")
	sh, ps, err := installscript.Render([]byte(allOptions))
	require.NoError(t, err)
	for _, script := range [][]byte{sh, ps} {
		assert.NotContains(t, string(script), "\r")
	}
}

func renderPowerShell(t *testing.T, settings string) []byte {
	t.Helper()
	_, script, err := installscript.Render([]byte(settings))
	require.NoError(t, err)
	return script
}

func powershell(t *testing.T, script []byte) *exec.Cmd {
	t.Helper()
	ps := "powershell.exe"
	if runtime.GOOS != "windows" {
		ps = "pwsh"
		if _, err := exec.LookPath(ps); err != nil {
			t.Skip("PowerShell unavailable")
		}
	}
	path := filepath.Join(t.TempDir(), "install.ps1")
	require.NoError(t, os.WriteFile(path, script, 0o600))
	return exec.CommandContext(t.Context(), ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path)
}

func TestPowerShellStagedName(t *testing.T) {
	for _, tc := range []struct{ name, settings, pattern string }{
		{"default", sample, `(?m)^stage=\.sample-[0-9a-f-]{36}\.exe\r?$`},
		{"short", sample + "windows: {clean_short_backups: true}", `(?m)^stage=\.sample-[0-9a-f]{8}\r?$`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture(t, "windows")
			script := string(renderPowerShell(t, tc.settings))
			const copyFile = "Copy-Item -LiteralPath $source -Destination $staged"
			script = strings.Replace(script, copyFile, copyFile+`
        Write-Host "stage=$([IO.Path]::GetFileName($staged))"`, 1)
			out, err := powershell(t, []byte(script)).CombinedOutput()
			require.NoError(t, err, "%s", out)
			assert.Regexp(t, tc.pattern, string(out))
		})
	}
}

func TestPowerShellStrictMode(t *testing.T) {
	f := fixture(t, "windows")
	t.Setenv("SAMPLE_VERSION", "")
	script := renderPowerShell(t, sample)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/latest" {
			http.Redirect(w, r, "/releases/tag/v1.2.3", http.StatusFound)
		}
	}))
	t.Cleanup(server.Close)
	body := strings.Replace(string(script), "https://github.com/$repo/releases/latest", server.URL+"/latest", 1)
	out, err := powershell(t, []byte("Set-StrictMode -Version Latest\n"+body)).CombinedOutput()
	require.NoError(t, err, "%s", out)
	require.FileExists(t, f.target)
}

func TestPowerShellPreservesBackup(t *testing.T) {
	for _, tc := range []struct {
		name, settings, filename string
	}{
		{"default", sample, ".sample-20261223.old"},
		{"uppercase", allOptions, ".sample-ABCDEF12.old"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, "windows")
			backup := filepath.Join(filepath.Dir(f.target), tc.filename)
			require.NoError(t, os.MkdirAll(filepath.Dir(backup), 0o755))
			require.NoError(t, os.WriteFile(backup, nil, 0o600))
			script := renderPowerShell(t, tc.settings)
			out, err := powershell(t, script).CombinedOutput()
			require.NoError(t, err, "%s", out)
			require.FileExists(t, backup)
		})
	}
}

func TestPowerShellRestartAfterEarlierUpgrade(t *testing.T) {
	for _, filename := range []string{
		".sample-12345678-1234-1234-1234-123456789abc.exe.old",
		".sample-install-12345678-1234-1234-1234-123456789abc.exe.old",
	} {
		t.Run(filename, func(t *testing.T) {
			f := fixture(t, "windows")
			dir := filepath.Dir(f.target)
			require.NoError(t, os.MkdirAll(dir, 0o755))
			require.NoError(t, os.WriteFile(f.target, nil, 0o600))
			backup := filepath.Join(dir, filename)
			require.NoError(t, os.WriteFile(backup, nil, 0o600))
			t.Setenv("LOCKED_BACKUP_NAME", filepath.Base(backup))
			// Simulate Windows refusing to delete only the copy that's still running.
			const lock = `
function Remove-Item {
    param([Parameter(ValueFromPipelineByPropertyName)][Alias('PSPath')]$LiteralPath, [switch]$Force, [switch]$Recurse)
    process {
        if ([System.IO.Path]::GetFileName($LiteralPath) -ne $env:LOCKED_BACKUP_NAME) {
            Microsoft.PowerShell.Management\Remove-Item -LiteralPath $LiteralPath -Force:$Force -Recurse:$Recurse
        }
    }
}
`
			out, err := powershell(t, append([]byte(lock), renderPowerShell(t, allOptions)...)).CombinedOutput()
			require.NoError(t, err, "%s", out)
			backups, err := filepath.Glob(filepath.Join(dir, "*.old"))
			require.NoError(t, err)
			require.Equal(t, []string{backup}, backups)
			assert.Contains(t, string(out), "Restart sample")
		})
	}
}

func TestPowerShellArmProbeFailure(t *testing.T) {
	f := fixtureArch(t, "windows", "amd64")
	script := renderPowerShell(t, allOptions)
	body := strings.Replace(string(script), "function Get-Architecture {", "function Get-Architecture { return 'arm64';", 1)
	body = strings.Replace(body, "return Invoke-WebRequest @parameters", "if ($Method -eq 'Head') { Write-Host 'Probe timed out'; throw 'timeout' }; return Invoke-WebRequest @parameters", 1)
	out, err := powershell(t, []byte(body)).CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), "Probe timed out")
	require.FileExists(t, f.target)
}

func TestRenderInvalidPrefix(t *testing.T) {
	for _, name := range []string{"my-app", "2app"} {
		sh, ps, err := installscript.Render([]byte(strings.Replace(sample, "sample", name, 1)))
		require.ErrorContains(t, err, "shell variable")
		assert.Nil(t, sh)
		assert.Nil(t, ps)
	}
}

func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "hold-stdout" {
		client := http.Client{Timeout: 15 * time.Second}
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, os.Getenv("SAMPLE_HOLD_STDOUT"), nil)
		if err != nil {
			os.Exit(1)
		}
		resp, err := client.Do(req)
		if err != nil {
			os.Exit(1)
		}
		resp.Body.Close()
		return
	}
	if len(os.Args) == 2 && os.Args[1] == "--help" {
		if os.Getenv("SAMPLE_HOLD_STDOUT") != "" {
			child := exec.CommandContext(context.Background(), os.Getenv("SAMPLE_CHILD"), "hold-stdout")
			child.Stdout = os.Stdout
			if err := child.Start(); err != nil {
				os.Exit(1)
			}
			return
		}
		if os.Getenv("SAMPLE_BROKEN") == "1" {
			os.Exit(1)
		}
		if os.Getenv("SAMPLE_READ_INPUT") == "1" {
			// Closing PowerShell's input writer can emit a UTF-8 BOM.
			input, err := io.ReadAll(os.Stdin)
			if err != nil || len(input) != 0 && string(input) != "\uFEFF" {
				os.Exit(1)
			}
		}
		return
	}
	os.Exit(m.Run())
}

func TestPowerShellIgnoresInheritedHelpOutput(t *testing.T) {
	fixture(t, "windows")
	// Hold stdout until the installer returns. The client's deadline breaks
	// the deadlock if the installer waits for EOF instead of the help process.
	connected := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(connected)
		select {
		case <-release:
		case <-r.Context().Done():
			assert.Fail(t, "child disconnected before the installer returned")
		}
	}))
	defer server.Close()
	defer close(release)
	exe, err := os.Executable()
	require.NoError(t, err)
	t.Setenv("SAMPLE_CHILD", exe)
	t.Setenv("SAMPLE_HOLD_STDOUT", server.URL)
	out, err := powershell(t, renderPowerShell(t, sample)).CombinedOutput()
	require.NoError(t, err, "%s", out)
	select {
	case <-connected:
	case <-time.After(15 * time.Second):
		require.Fail(t, "help child did not connect")
	}
}

func TestPowerShellClosesHelpInput(t *testing.T) {
	fixture(t, "windows")
	script := string(renderPowerShell(t, sample))
	// Feed an accidentally open pipe before the installer waits for output.
	// Otherwise the installer and the program would wait for each other.
	const drain = "[void]$process.StandardOutput.BaseStream.CopyToAsync"
	body := strings.Replace(script, drain, `
                try {
                    $process.StandardInput.WriteLine('unexpected input')
                    $process.StandardInput.Close()
                } catch [ObjectDisposedException] {}
                `+drain, 1)
	require.NotEqual(t, script, body)
	checkHelpInput(t, powershell(t, []byte(body)))
}

func checkHelpInput(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	t.Setenv("SAMPLE_READ_INPUT", "1")
	cmd.Stdin = strings.NewReader("installer input\n")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestPowerShellRejectsBrokenUpgrade(t *testing.T) {
	f := fixture(t, "windows")
	f.rejectBrokenUpgrade(t, powershell(t, renderPowerShell(t, sample)))
}

func TestPowerShellRejectsInvalidExecutable(t *testing.T) {
	f := fixtureProgram(t, "windows", runtime.GOARCH, []byte{0, 1, 2, 3})
	f.rejectBrokenUpgrade(t, powershell(t, renderPowerShell(t, sample)))
}

func (f installerFixture) rejectBrokenUpgrade(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	dir := filepath.Dir(f.target)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(f.target, []byte("original"), 0o755))
	t.Setenv("SAMPLE_BROKEN", "1")
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "%s", out)
	assert.Contains(t, string(out), "cannot run")
	assert.NotContains(t, string(out), "Installed ")
	data, err := os.ReadFile(f.target)
	require.NoError(t, err)
	assert.Equal(t, "original", string(data))
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, files, 1)
}

func TestSampleProcess(t *testing.T) {
	if os.Getenv("SAMPLE_HELPER") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		fmt.Println("pong")
	}
}

type installerFixture struct {
	home, target, sums, filename string
}

func fixture(t *testing.T, goos string, zipExtras ...string) installerFixture {
	t.Helper()
	return fixtureArch(t, goos, runtime.GOARCH, zipExtras...)
}

func fixtureArch(t *testing.T, goos, arch string, zipExtras ...string) installerFixture {
	t.Helper()
	exe, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(exe)
	require.NoError(t, err)
	return fixtureProgram(t, goos, arch, data, zipExtras...)
}

func fixtureProgram(t *testing.T, goos, arch string, data []byte, zipExtras ...string) installerFixture {
	t.Helper()
	home := hometest.Isolate(t)
	dir := filepath.Join(home, "user's bin")
	t.Setenv("SAMPLE_INSTALL_DIR", dir)
	t.Setenv("SAMPLE_VERSION", "v1.2.3")
	t.Setenv("SAMPLE_NO_MODIFY_PATH", "1")
	t.Setenv("SAMPLE_SKIP_CHECKSUM", "")
	var archive bytes.Buffer
	name := "sample"
	platform := goos + "_" + arch + ".tar.gz"
	if goos == "windows" {
		name += ".exe"
		platform = "windows_" + arch + ".zip"
		z := zip.NewWriter(&archive)
		header := &zip.FileHeader{Name: name, Method: zip.Store}
		header.SetMode(0o755)
		w, err := z.CreateHeader(header)
		require.NoError(t, err)
		_, err = w.Write(data)
		require.NoError(t, err)
		for _, extra := range zipExtras {
			_, err := z.Create(extra)
			require.NoError(t, err)
		}
		require.NoError(t, z.Close())
	} else {
		gz, err := gzip.NewWriterLevel(&archive, gzip.BestSpeed)
		require.NoError(t, err)
		tw := tar.NewWriter(gz)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(data))}))
		_, err = tw.Write(data)
		require.NoError(t, err)
		require.NoError(t, tw.Close())
		require.NoError(t, gz.Close())
	}
	filename := "sample_1.2.4_" + platform
	old := "sample_1.2.3_" + platform
	root := t.TempDir()
	sums := filepath.Join(root, "SHA256SUMS")
	require.NoError(t, os.WriteFile(filepath.Join(root, filename), archive.Bytes(), 0o600))
	require.NoError(t, os.Link(filepath.Join(root, filename), filepath.Join(root, old)))
	digest := sha256.Sum256(archive.Bytes())
	require.NoError(t, os.WriteFile(sums, fmt.Appendf(nil, "%x  %s\n%x  %s\n", digest, old, digest, filename), 0o600))
	server := httptest.NewServer(http.FileServer(http.Dir(root)))
	t.Cleanup(server.Close)
	t.Setenv("SAMPLE_RELEASE_BASE_URL", server.URL)
	return installerFixture{home, filepath.Join(dir, name), sums, filename}
}

func (f installerFixture) upgrade(t *testing.T, install func() *exec.Cmd) string {
	t.Helper()
	run := func() string {
		out, err := install().CombinedOutput()
		require.NoError(t, err, "%s", out)
		assert.Contains(t, string(out), "Try 'sample' with $HOME")
		return string(out)
	}
	run()
	before, err := os.Stat(f.target)
	require.NoError(t, err)
	// Windows loads file identity by path on the first SameFile call.
	require.True(t, os.SameFile(before, before))
	cmd := exec.CommandContext(t.Context(), f.target, "-test.run=^TestSampleProcess$")
	cmd.Env = append(os.Environ(), "SAMPLE_HELPER=1")
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
	reader := bufio.NewReader(out)
	ping := func() {
		_, err := io.WriteString(in, "ping\n")
		require.NoError(t, err)
		reply, err := reader.ReadString('\n')
		require.NoError(t, err)
		require.Equal(t, "pong", strings.TrimSpace(reply))
	}
	ping()
	t.Setenv("SAMPLE_VERSION", "v1.2.4")
	output := run()
	ping()
	after, err := os.Stat(f.target)
	require.NoError(t, err)
	assert.False(t, os.SameFile(before, after))
	return output
}

func (f installerFixture) clash(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	require.NoError(t, os.MkdirAll(f.target, 0o755))
	t.Setenv("SAMPLE_RELEASE_BASE_URL", "invalid")
	out, err := cmd.CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "is a directory")
	assert.NotContains(t, string(out), "fallback")
}

func TestRenderAdviceLines(t *testing.T) {
	sh, ps, err := installscript.Render([]byte(`name: sample
repo: example/sample
url: https://example.org
next_steps: |-
  sample init

  sample show '100% $HOME' ‘now’
unix:
  after_upgrade: |-
    Restart 'sample'
    sample status
windows:
  after_upgrade: |-
    Restart ‚sample‛
    sample status
`))
	require.NoError(t, err)
	assert.Contains(t, string(sh), `printf '%s\n' 'sample init'
    printf '%s\n' ''
    printf '%s\n' 'sample show '\''100% $HOME'\'' ‘now’'`)
	assert.Contains(t, string(sh), `printf '%s\n' 'Restart '\''sample'\'''
        printf '%s\n' 'sample status'`)
	assert.Contains(t, string(ps), `Write-Info 'sample init'
        Write-Info ''
        Write-Info 'sample show ''100% $HOME'' ‘‘now’’'`)
	assert.Contains(t, string(ps), `Write-WarningMessage 'Restart ‚‚sample‛‛'
            Write-WarningMessage 'sample status'`)
}

func TestPowerShellShadowedBinary(t *testing.T) {
	sep := string(os.PathListSeparator)
	for _, tc := range []struct {
		name     string
		setup    func(t *testing.T, f installerFixture, olderDir string) (pathEnv, wantFile string)
		wantWarn bool
	}{
		{
			name: "earlier copy in PATH",
			setup: func(t *testing.T, _ installerFixture, olderDir string) (string, string) {
				t.Helper()
				older := filepath.Join(olderDir, "sample.exe")
				require.NoError(t, os.WriteFile(older, nil, 0o600))
				return olderDir + sep + os.Getenv("PATH"), older
			},
			wantWarn: true,
		},
		{
			name: "earlier cmd shim in PATHEXT",
			setup: func(t *testing.T, _ installerFixture, olderDir string) (string, string) {
				t.Helper()
				t.Setenv("PATHEXT", ".COM;.EXE;.BAT;.CMD")
				older := filepath.Join(olderDir, "sample.cmd")
				require.NoError(t, os.WriteFile(older, nil, 0o600))
				return olderDir + sep + os.Getenv("PATH"), older
			},
			wantWarn: true,
		},
		{
			name: "later copy after install dir",
			setup: func(t *testing.T, f installerFixture, olderDir string) (string, string) {
				t.Helper()
				require.NoError(t, os.WriteFile(filepath.Join(olderDir, "sample.exe"), nil, 0o600))
				return filepath.Dir(f.target) + sep + olderDir + sep + os.Getenv("PATH"), ""
			},
			wantWarn: false,
		},
		{
			name: "earlier directory with same name",
			setup: func(t *testing.T, f installerFixture, olderDir string) (string, string) {
				t.Helper()
				require.NoError(t, os.Mkdir(filepath.Join(olderDir, "sample.exe"), 0o755))
				return olderDir + sep + filepath.Dir(f.target) + sep + os.Getenv("PATH"), ""
			},
			wantWarn: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, "windows")
			olderDir := t.TempDir()
			pathEnv, wantFile := tc.setup(t, f, olderDir)
			t.Setenv("PATH", pathEnv)
			out, err := powershell(t, renderPowerShell(t, sample)).CombinedOutput()
			require.NoError(t, err, "%s", out)
			if tc.wantWarn {
				assert.Contains(t, string(out), wantFile)
				assert.Contains(t, string(out), "earlier in PATH")
			} else {
				assert.NotContains(t, string(out), "earlier in PATH")
			}
		})
	}
}

func TestPowerShellAddToUserPath(t *testing.T) {
	for _, tc := range []struct {
		name           string
		initialValue   string
		initialKind    string
		missing        bool
		wantValue      func(dir string) string
		wantKind       string
		wantAdded      bool
		wantBroadcasts int
	}{
		{
			name:           "preserves variables and ExpandString",
			initialValue:   `%NVM_HOME%;%USERPROFILE%\AppData\Local\Microsoft\WindowsApps`,
			initialKind:    "ExpandString",
			wantValue:      func(dir string) string { return `%NVM_HOME%;%USERPROFILE%\AppData\Local\Microsoft\WindowsApps;` + dir },
			wantKind:       "ExpandString",
			wantAdded:      true,
			wantBroadcasts: 1,
		},
		{
			name:           "preserves String kind",
			initialValue:   `C:\tools`,
			initialKind:    "String",
			wantValue:      func(dir string) string { return `C:\tools;` + dir },
			wantKind:       "String",
			wantAdded:      true,
			wantBroadcasts: 1,
		},
		{
			name:           "handles missing Path",
			missing:        true,
			wantValue:      func(dir string) string { return dir },
			wantKind:       "ExpandString",
			wantAdded:      true,
			wantBroadcasts: 1,
		},
		{
			name:           "recognizes variable entry already in Path",
			initialValue:   `%NVM_HOME%;%SAMPLE_TEST_DIR%`,
			initialKind:    "ExpandString",
			wantValue:      func(string) string { return `%NVM_HOME%;%SAMPLE_TEST_DIR%` },
			wantKind:       "ExpandString",
			wantAdded:      false,
			wantBroadcasts: 0,
		},
		{
			name:           "avoids double semicolon on trailing separator",
			initialValue:   `%NVM_HOME%;`,
			initialKind:    "ExpandString",
			wantValue:      func(dir string) string { return `%NVM_HOME%;` + dir },
			wantKind:       "ExpandString",
			wantAdded:      true,
			wantBroadcasts: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, "windows")
			dir := filepath.Dir(f.target)
			t.Setenv("SAMPLE_NO_MODIFY_PATH", "")
			t.Setenv("NVM_HOME", filepath.Join(f.home, "nvm"))
			t.Setenv("USERPROFILE", f.home)
			t.Setenv("SAMPLE_TEST_DIR", dir)

			stateFile := filepath.Join(t.TempDir(), "reg-state.txt")
			t.Setenv("REG_STATE_FILE", stateFile)
			t.Setenv("REG_INIT_MISSING", strconv.FormatBool(tc.missing))
			t.Setenv("REG_INIT_VALUE", tc.initialValue)
			t.Setenv("REG_INIT_KIND", tc.initialKind)

			script := string(renderPowerShell(t, sample))
			body := replacePowerShellFunction(t, script, "Open-UserEnvironmentKey", `    function Open-UserEnvironmentKey {
        $script:fakeRegState = [pscustomobject]@{
            Missing = ($env:REG_INIT_MISSING -eq 'true')
            Value = $env:REG_INIT_VALUE
            Kind = if ($env:REG_INIT_KIND) { [Microsoft.Win32.RegistryValueKind]::$($env:REG_INIT_KIND) } else { $null }
            Writes = 0
            Broadcasts = 0
        }
        $key = New-Object psobject
        $key | Add-Member -MemberType ScriptMethod -Name GetValue -Value {
            param($name, $default, $options)
            if ($name -ine 'Path') { throw "unexpected value name: $name" }
            if ($options -ne [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames) {
                throw "must pass DoNotExpandEnvironmentNames, got: $options"
            }
            if ($script:fakeRegState.Missing) { return $default }
            return $script:fakeRegState.Value
        }
        $key | Add-Member -MemberType ScriptMethod -Name GetValueKind -Value {
            param($name)
            if ($script:fakeRegState.Missing) { throw [System.IO.IOException]::new("missing value $name") }
            return $script:fakeRegState.Kind
        }
        $key | Add-Member -MemberType ScriptMethod -Name SetValue -Value {
            param($name, $value, $kind)
            if ($name -ine 'Path') { throw "unexpected value name: $name" }
            $script:fakeRegState.Missing = $false
            $script:fakeRegState.Value = $value
            $script:fakeRegState.Kind = $kind
            $script:fakeRegState.Writes++
        }
        $key | Add-Member -MemberType ScriptMethod -Name Dispose -Value {
            $s = $script:fakeRegState
            Set-Content -LiteralPath $env:REG_STATE_FILE -Value @($s.Kind.ToString(), $s.Writes, $s.Broadcasts, $s.Value)
        }
        return $key
    }`)
			body = replacePowerShellFunction(t, body, "Send-EnvironmentChange", `    function Send-EnvironmentChange {
        $script:fakeRegState.Broadcasts++
        $s = $script:fakeRegState
        Set-Content -LiteralPath $env:REG_STATE_FILE -Value @($s.Kind.ToString(), $s.Writes, $s.Broadcasts, $s.Value)
    }`)

			out, err := powershell(t, []byte(body)).CombinedOutput()
			require.NoError(t, err, "%s", out)

			if tc.wantAdded {
				assert.Contains(t, string(out), "Added "+dir+" to PATH")
			} else {
				assert.NotContains(t, string(out), "Added "+dir+" to PATH")
			}

			raw, err := os.ReadFile(stateFile)
			require.NoError(t, err)
			lines := strings.Split(strings.TrimRight(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n"), "\n")
			require.Len(t, lines, 4, "state file: %q", string(raw))
			assert.Equal(t, tc.wantKind, lines[0])
			assert.Equal(t, strconv.Itoa(tc.wantBroadcasts), lines[1], "write count")
			assert.Equal(t, strconv.Itoa(tc.wantBroadcasts), lines[2], "broadcast count")
			assert.Equal(t, tc.wantValue(dir), lines[3])
		})
	}
}

func replacePowerShellFunction(t *testing.T, script, name, replacement string) string {
	t.Helper()
	header := "    function " + name + " {"
	start := strings.Index(script, header)
	require.NotEqual(t, -1, start, "missing function %s", name)
	end := strings.Index(script[start:], "\n    }\n")
	require.NotEqual(t, -1, end, "missing closing brace for function %s", name)
	return script[:start] + replacement + script[start+end+len("\n    }"):]
}
