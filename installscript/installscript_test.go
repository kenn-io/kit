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
	return powershellContext(t, t.Context(), script)
}

func powershellContext(t *testing.T, ctx context.Context, script []byte) *exec.Cmd {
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
	return exec.CommandContext(ctx, ps, "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path)
}

func TestPowerShellStagedName(t *testing.T) {
	for _, tc := range []struct{ name, settings, pattern string }{
		{"default", sample, `(?m)^stage=\.sample-install-[0-9a-f-]{36}\.exe\r?$`},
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
	f := fixture(t, "windows")
	dir := filepath.Dir(f.target)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(f.target, nil, 0o600))
	backup := filepath.Join(dir, ".sample-install-12345678-1234-1234-1234-123456789abc.exe.old")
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
	if len(os.Args) == 2 && os.Args[1] == "--help" {
		if marker := os.Getenv("SAMPLE_HANG"); marker != "" {
			if _, err := os.Stdin.Read(make([]byte, 1)); err == io.EOF {
				if err := os.WriteFile(marker, nil, 0o600); err != nil {
					panic(err)
				}
			}
			// Hold stdout open, but eventually succeed if the installer never stops us.
			time.Sleep(4 * time.Second)
			return
		}
		if filepath.Dir(os.Args[0]) != os.Getenv("SAMPLE_EXPECT_DIR") || os.Getenv("SAMPLE_BROKEN") == "1" {
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

func TestPowerShellRunCheckTimeout(t *testing.T) {
	f := fixture(t, "windows")
	script := bytes.ReplaceAll(renderPowerShell(t, sample), []byte("60000"), []byte("1000"))
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	f.rejectHangingUpgrade(t, powershellContext(t, ctx, script))
	require.NoError(t, ctx.Err())
}

func (f installerFixture) rejectHangingUpgrade(t *testing.T, cmd *exec.Cmd) string {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "stdin-closed")
	t.Setenv("SAMPLE_HANG", marker)
	cmd.Stdin = strings.NewReader("installer input\n")
	cmd.WaitDelay = time.Second
	out := f.rejectUpgrade(t, cmd)
	assert.FileExists(t, marker)
	return out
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
	t.Setenv("SAMPLE_BROKEN", "1")
	f.rejectUpgrade(t, cmd)
}

func (f installerFixture) rejectUpgrade(t *testing.T, cmd *exec.Cmd) string {
	t.Helper()
	dir := filepath.Dir(f.target)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(f.target, []byte("original"), 0o755))
	out, err := cmd.CombinedOutput()
	assert.Error(t, err, "%s", out)
	assert.Contains(t, string(out), "cannot run")
	assert.NotContains(t, string(out), "Installed ")
	data, err := os.ReadFile(f.target)
	require.NoError(t, err)
	assert.True(t, string(data) == "original", "installer replaced the original program")
	files, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, files, 1)
	return string(out)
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
	t.Setenv("SAMPLE_EXPECT_DIR", dir)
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

func (f installerFixture) upgrade(t *testing.T, install func() *exec.Cmd) {
	t.Helper()
	run := func() {
		out, err := install().CombinedOutput()
		require.NoError(t, err, "%s", out)
		assert.Contains(t, string(out), "Try 'sample' with $HOME")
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
	run()
	ping()
	after, err := os.Stat(f.target)
	require.NoError(t, err)
	assert.False(t, os.SameFile(before, after))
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
windows:
  after_upgrade: |-
    Restart ‚sample‛
    sample status
`))
	require.NoError(t, err)
	assert.Contains(t, string(sh), `printf '%s\n' 'sample init'
    printf '%s\n' ''
    printf '%s\n' 'sample show '\''100% $HOME'\'' ‘now’'`)
	assert.Contains(t, string(ps), `Write-Info 'sample init'
        Write-Info ''
        Write-Info 'sample show ''100% $HOME'' ‘‘now’’'`)
	assert.Contains(t, string(ps), `Write-WarningMessage 'Restart ‚‚sample‛‛'
            Write-WarningMessage 'sample status'`)
}
