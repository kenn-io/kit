//go:build unix

package installscript_test

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/installscript"
)

func shell(t *testing.T, settings string) *exec.Cmd {
	t.Helper()
	script, _, err := installscript.Render([]byte(settings))
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), "sh")
	cmd.Stdin = bytes.NewReader(script)
	return cmd
}

func TestShellWithoutSort(t *testing.T) {
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "sort"), []byte("#!/bin/sh\nexit 127\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	for _, extras := range []string{"false", "true"} {
		t.Run("archive_extras="+extras, func(t *testing.T) {
			f := fixture(t, runtime.GOOS)
			out, err := shell(t, sample+"archive_extras: "+extras).CombinedOutput()
			require.NoError(t, err, "%s", out)
			assert.FileExists(t, f.target)
		})
	}
	t.Run("with extras", func(t *testing.T) {
		f := fixture(t, "windows", "LICENSE", "NOTICE")
		gitBash(t, f)
		err := shell(t, sample+"unix: {git_bash: true}\narchive_extras: true").Run()
		require.Error(t, err)
		assert.NoFileExists(t, f.target)
	})
}

func TestShellWithoutHome(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	t.Setenv("HOME", "")
	t.Setenv("SAMPLE_INSTALL_DIR", "")
	t.Setenv("SAMPLE_VERSION", "invalid")
	const settings = sample + "unix: {user_only: true}"
	out, err := shell(t, settings).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "Set HOME or SAMPLE_INSTALL_DIR to choose an install directory.")

	t.Setenv("SAMPLE_VERSION", "v1.2.3")
	t.Setenv("SAMPLE_INSTALL_DIR", filepath.Dir(f.target))
	t.Setenv("SHELL", "/bin/fish")
	t.Setenv("XDG_CONFIG_HOME", f.home)
	t.Setenv("SAMPLE_NO_MODIFY_PATH", "")
	out, err = shell(t, settings).CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.FileExists(t, f.target)
	assert.NoFileExists(t, filepath.Join(f.home, "fish", "config.fish"))
	assert.Contains(t, string(out), "fish_add_path --append --path")
	assert.Contains(t, string(out), "add that line to your shell's startup file")
}

func TestShellClosesHelpInput(t *testing.T) {
	fixture(t, runtime.GOOS)
	script, _, err := installscript.Render([]byte(sample))
	require.NoError(t, err)
	checkHelpInput(t, exec.CommandContext(t.Context(), "sh", "-c", string(script)))
}

func TestShellUpgrade(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("SAMPLE_NO_MODIFY_PATH", "")
	out := f.upgrade(t, func() *exec.Cmd { return shell(t, sample+"unix: {after_upgrade: Restart sample}") })
	assert.Contains(t, out, "Restart sample")
	for _, name := range []string{".bashrc", ".profile"} {
		cmd := exec.CommandContext(t.Context(), "bash", "--noprofile", "--norc", "-c", `source "$1"; command -v sample`, "bash", filepath.Join(f.home, name))
		cmd.Env = append(os.Environ(), "PATH="+t.TempDir())
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		assert.Equal(t, f.target, strings.TrimSpace(string(out)))
	}
	require.NoError(t, os.WriteFile(f.sums, []byte(strings.Repeat("0", 64)+"  "+f.filename), 0o600))
	before, err := os.Stat(f.target)
	require.NoError(t, err)
	for _, value := range []string{"", "true", "yes"} {
		t.Run("SAMPLE_SKIP_CHECKSUM="+value, func(t *testing.T) {
			t.Setenv("SAMPLE_SKIP_CHECKSUM", value)
			out, err := shell(t, allOptions).CombinedOutput()
			require.Error(t, err)
			assert.Contains(t, string(out), "Checksum mismatch")
			after, err := os.Stat(f.target)
			require.NoError(t, err)
			assert.True(t, os.SameFile(before, after))
		})
	}
}

func TestShellVerifyRejectsDownload(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	out, err := shell(t, sample+`unix:
  verify: |
    test -x "$program" || return 1
    echo "Rejected $version" >&2
    return 1
`).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "Rejected v1.2.3")
	assert.NoFileExists(t, f.target)
}

func TestShellDirectoryFailureWithoutSudo(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	dir := filepath.Dir(f.target) + `\new`
	t.Setenv("SAMPLE_INSTALL_DIR", dir)
	require.NoError(t, os.WriteFile(dir, nil, 0o600))
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "sudo"), []byte("#!/bin/sh\necho 'sudo called' >&2\nexit 1\n"), 0o700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	out, err := shell(t, sample).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "Cannot install: "+dir+" is not a directory. Move or delete it, then try again.")
	assert.NotContains(t, string(out), "Downloading")
	assert.NotContains(t, string(out), "sudo called")

	parent := filepath.Dir(f.target)
	require.NoError(t, os.WriteFile(parent, nil, 0o600))
	child := filepath.Join(parent, "bin")
	t.Setenv("SAMPLE_INSTALL_DIR", child)
	out, err = shell(t, sample).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "Cannot create "+child)
	assert.NotContains(t, string(out), "sudo called")
}

func TestShellFallbackWhenInstallDirIsFile(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	dir := filepath.Dir(f.target)
	require.NoError(t, os.WriteFile(dir, nil, 0o600))
	t.Setenv("SAMPLE_INSTALL_DIR", dir+"/")
	out, err := shell(t, sample+`unix:
  fallback: |
    install_dir="$HOME/alternate"
    mkdir "$install_dir" && touch "$install_dir/sample" && chmod +x "$install_dir/sample"
`).CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), dir+"/ is not a directory")
	assert.NotContains(t, string(out), "Downloading")
	assert.FileExists(t, filepath.Join(f.home, "alternate", "sample"))
}

func TestShellTempDirFailure(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "mktemp"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	out, err := shell(t, sample).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "Installation failed.")

	out, err = shell(t, sample+`unix:
  fallback: |
    mkdir -p "$GOBIN" && touch "$GOBIN/sample" && chmod +x "$GOBIN/sample"
`).CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.FileExists(t, f.target)
}

func TestShellFallbackAfterDirectoryFailure(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("SAMPLE_NO_MODIFY_PATH", "")
	parent := filepath.Dir(f.target)
	require.NoError(t, os.WriteFile(parent, nil, 0o600))
	dir := filepath.Join(parent, "bin")
	t.Setenv("SAMPLE_INSTALL_DIR", dir)
	out, err := shell(t, sample+`unix:
  user_only: true
  fallback: |
    install_dir="$HOME/alternate"
    mkdir "$install_dir" && cp "$program" "$install_dir/sample"
`).CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Contains(t, string(out), "Cannot create "+dir)
	cmd := exec.CommandContext(t.Context(), "bash", "--noprofile", "--norc", "-c", `source "$HOME/.bashrc"; command -v sample`)
	cmd.Env = append(os.Environ(), "PATH="+t.TempDir())
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.Equal(t, filepath.Join(f.home, "alternate", "sample"), strings.TrimSpace(string(out)))
}

func TestShellRejectsBrokenUpgrade(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	f.rejectBrokenUpgrade(t, shell(t, allOptions))
}

func TestShellRejectedDownloadSkipsFallback(t *testing.T) {
	for _, tc := range []struct {
		name, checksum, verify, reason string
		setup                          func(t *testing.T, f installerFixture)
	}{
		{"no SHA256SUMS", "required", "true", "Could not download SHA256SUMS", func(t *testing.T, f installerFixture) {
			t.Helper()
			require.NoError(t, os.Remove(f.sums))
		}},
		{"no checksum entry", "required", "true", "SHA256SUMS has no entry", func(t *testing.T, f installerFixture) {
			t.Helper()
			require.NoError(t, os.Truncate(f.sums, 0))
		}},
		{"unexpected file", "required", "true", "must contain only sample", func(t *testing.T, _ installerFixture) {
			t.Helper()
			bin := t.TempDir()
			require.NoError(t, os.WriteFile(filepath.Join(bin, "tar"), []byte("#!/bin/sh\nprintf 'sample\\nextra\\n'\n"), 0o755))
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
		}},
		{"app check", "required", "echo Rejected >&2; return 1", "Rejected", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, runtime.GOOS)
			skipRetryDelay(t)
			require.NoError(t, os.MkdirAll(filepath.Dir(f.target), 0o755))
			require.NoError(t, os.WriteFile(f.target, []byte("original"), 0o755))
			if tc.setup != nil {
				tc.setup(t, f)
			}
			out, err := shell(t, sample+"unix:\n  checksum: "+tc.checksum+"\n  fallback: echo fallback\n  verify: |\n    "+tc.verify).CombinedOutput()
			require.Error(t, err, "%s", out)
			assert.Contains(t, string(out), tc.reason)
			assert.Contains(t, string(out), "Installation failed.")
			assert.NotContains(t, string(out), "fallback")
			data, err := os.ReadFile(f.target)
			require.NoError(t, err)
			assert.Equal(t, "original", string(data))
		})
	}
}

func TestShellFallbackWithoutTool(t *testing.T) {
	for _, tc := range []struct {
		name, checksum, reason string
		tools                  []string
	}{
		{"checksum", "required", "Neither sha256sum nor shasum is installed", nil},
		{"tar", "none", "tar: (command )?not found", nil},
		{"gzip", "required", "gzip: Cannot exec", []string{"tar", "sha256sum"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "gzip" && runtime.GOOS != "linux" {
				t.Skip("only GNU tar runs a separate gzip")
			}
			fixture(t, runtime.GOOS)
			onlyTools(t, append(tc.tools, "sh", "uname", "mktemp", "grep", "cat", "rm", "awk", "curl")...)
			out, err := shell(t, sample+"unix: {checksum: "+tc.checksum+", fallback: echo fallback}").CombinedOutput()
			require.Error(t, err, "%s", out) // The stub fallback installs nothing.
			assert.Regexp(t, tc.reason, string(out))
			assert.Contains(t, string(out), "fallback")
		})
	}
}

// A tool that breaks, say on a full disk, hasn't found anything wrong with the download.
func TestShellFallbackAfterBrokenTool(t *testing.T) {
	const broken = "echo 'disk full' >&2; exit 1"
	for _, tc := range []struct {
		name, goos, settings string
		stubs                map[string]string
	}{
		{"hash", runtime.GOOS, "", map[string]string{"sha256sum": broken}},
		{"extract", runtime.GOOS, "", map[string]string{"tar": `[ "$1" = -tzf ] && echo sample && exit; ` + broken}},
		{"chmod", runtime.GOOS, "", map[string]string{"chmod": broken}},
		{"sort", runtime.GOOS, "archive_extras: true\n", map[string]string{
			"tar":  `printf 'sample\nLICENSE\nNOTICE\n'`,
			"sort": broken,
		}},
		{"unzip", "windows", "", map[string]string{"unzip": `[ "$1" = -Z1 ] && echo sample.exe && exit; ` + broken}},
		{"powershell", "windows", "", map[string]string{
			"powershell.exe": `case "$*" in *OpenRead*) echo sample.exe; exit ;; esac; ` + broken,
		}},
		{"tr", "windows", "", map[string]string{
			"powershell.exe": "echo sample.exe",
			"tr":             broken,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, tc.goos)
			checksum := "required"
			if tc.stubs["powershell.exe"] != "" {
				checksum = "none"                                                      // Not every system has sha256sum to link.
				onlyTools(t, "sh", "mktemp", "grep", "cat", "rm", "awk", "curl", "tr") // No unzip.
			}
			if tc.goos == "windows" {
				gitBash(t, f)
			}
			bin := t.TempDir()
			for tool, body := range tc.stubs {
				require.NoError(t, os.WriteFile(filepath.Join(bin, tool), []byte("#!/bin/sh\n"+body+"\n"), 0o755))
			}
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			out, err := shell(t, sample+tc.settings+"unix: {git_bash: true, fallback: echo fallback, checksum: "+checksum+"}").CombinedOutput()
			require.Error(t, err, "%s", out) // The stub fallback installs nothing.
			assert.Contains(t, string(out), "disk full")
			assert.Contains(t, string(out), "fallback")
		})
	}
}

// onlyTools leaves just the named programs on PATH.
func onlyTools(t *testing.T, tools ...string) {
	t.Helper()
	bin := t.TempDir()
	for _, tool := range tools {
		path, err := exec.LookPath(tool)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(path, filepath.Join(bin, tool)))
	}
	t.Setenv("PATH", bin)
}

func skipRetryDelay(t *testing.T) {
	t.Helper()
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "sleep"), []byte("#!/bin/sh\n"), 0o755))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
}

func TestShellRunCheckOutput(t *testing.T) {
	fixtureProgram(t, runtime.GOOS, runtime.GOARCH, []byte(`#!/bin/sh
echo "sample usage"
echo "missing library" >&2
exit 1
`))
	out, err := shell(t, allOptions).CombinedOutput()
	require.Error(t, err, "%s", out)
	assert.Contains(t, string(out), "missing library")
	assert.NotContains(t, string(out), "sample usage")
	assert.NotContains(t, string(out), "unchanged")
}

func TestShellRejectsEmptyUpgrade(t *testing.T) {
	f := fixtureProgram(t, runtime.GOOS, runtime.GOARCH, nil)
	f.rejectBrokenUpgrade(t, shell(t, sample))
}

func TestShellFallbackWithoutProgram(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	skipRetryDelay(t)
	t.Setenv("SAMPLE_VERSION", "v9.9.9") // No such release to download.
	out, err := shell(t, allOptions).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "fallback")
	assert.Contains(t, string(out), "Missing or not executable: "+f.target)
	assert.NotContains(t, string(out), "Installed sample")
}

func TestShellNotExecutable(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "chmod"), []byte("#!/bin/sh\n/bin/chmod -x \"$2\"\n"), 0o700))
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	out, err := shell(t, sample).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "cannot run")
	assert.NoFileExists(t, f.target)
	assert.NotContains(t, string(out), "Installed sample")
}

func TestShellClash(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	f.clash(t, shell(t, allOptions))
}

func TestShellMultilineVersion(t *testing.T) {
	fixture(t, runtime.GOOS)
	t.Setenv("SAMPLE_VERSION", "v1.2.3\nextra")
	out, err := shell(t, sample).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "Expected vX.Y.Z")
	assert.NotContains(t, string(out), "Downloading")
}

// needsUnzip skips a test that unpacks a real archive where unzip is missing.
// CI has to have it.
func needsUnzip(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("unzip"); err != nil && os.Getenv("CI") == "" {
		t.Skip("needs unzip")
	}
}

func gitBash(t *testing.T, f installerFixture) {
	t.Helper()
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "uname"), []byte(`#!/bin/sh
case "$1" in
    -s) echo MINGW64_NT ;;
    -m) echo `+runtime.GOARCH+` ;;
esac
`), 0o755))
	t.Setenv("SAMPLE_INSTALL_DIR", `C:\tools\sample`)
	t.Setenv("UNIX_DIR", filepath.Dir(f.target))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "cygpath"), []byte(`#!/bin/sh
[ "$1" = -u ] && [ "$2" = 'C:\tools\sample' ] && echo "$UNIX_DIR"
`), 0o755))
}

func TestShellGitBashSingleFileZip(t *testing.T) {
	needsUnzip(t)
	f := fixture(t, "windows")
	gitBash(t, f)
	out, err := shell(t, sample+"unix: {git_bash: true}\n").CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.FileExists(t, f.target)
}

func TestShellPathTrailingSlash(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	dir := filepath.Dir(f.target)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("SAMPLE_INSTALL_DIR", dir+"/")
	t.Setenv("SAMPLE_NO_MODIFY_PATH", "")
	t.Setenv("SHELL", "/bin/bash")
	out, err := shell(t, sample).CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.NoFileExists(t, filepath.Join(f.home, ".bashrc"))
}

func TestShellGitBashZipLayout(t *testing.T) {
	needsUnzip(t)
	f := fixture(t, "windows", "LICENSE", "NOTICE")
	gitBash(t, f)
	const settings = sample + "unix: {git_bash: true}\n"
	out, err := shell(t, settings).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "must contain only sample.exe")
	assert.NoFileExists(t, f.target)
	out, err = shell(t, settings+"archive_extras: true").CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.FileExists(t, f.target)
}

func TestShellProfiles(t *testing.T) {
	f := fixture(t, runtime.GOOS)
	t.Setenv("ZDOTDIR", t.TempDir())
	zshrc := filepath.Join(os.Getenv("ZDOTDIR"), ".zshrc")
	require.NoError(t, os.WriteFile(zshrc, []byte("export PATH=$EMPTY_PATH\n"), 0o600))
	t.Setenv("SAMPLE_NO_MODIFY_PATH", "")
	require.NoError(t, os.WriteFile(f.sums, nil, 0o600))
	for _, tc := range []struct{ shell, mode, profile, line string }{
		{"zsh", "skippable", ".zshenv", "export PATH="},
		{"fish", "optional", ".config/fish/config.fish", "fish_add_path --append --path "},
		{"bash", "none", ".bashrc", "export PATH="},
	} {
		t.Run(tc.shell, func(t *testing.T) {
			t.Setenv("SHELL", "/bin/"+tc.shell)
			t.Setenv("SAMPLE_SKIP_CHECKSUM", "1")
			out, err := shell(t, sample+"unix: {checksum: "+tc.mode+"}").CombinedOutput()
			require.NoError(t, err, "%s", out)
			if tc.mode == "optional" {
				assert.Contains(t, string(out), "integrity not verified")
			}
			data, err := os.ReadFile(filepath.Join(f.home, tc.profile))
			require.NoError(t, err)
			assert.Contains(t, string(data), tc.line)
			assert.Contains(t, string(data), f.home)
			assert.NotContains(t, string(out), "startup file")
			if tc.shell == "zsh" {
				t.Setenv("EMPTY_PATH", t.TempDir())
				rc, err := os.ReadFile(zshrc)
				require.NoError(t, err)
				require.NoError(t, os.WriteFile(zshrc, append(rc, "export PATH=$EMPTY_PATH\n"...), 0o600))
				require.NoError(t, os.WriteFile(filepath.Join(os.Getenv("ZDOTDIR"), ".zlogin"), []byte("export PATH=$EMPTY_PATH\n"), 0o600))
				out, err := shell(t, sample+"unix: {checksum: "+tc.mode+"}").CombinedOutput()
				require.NoError(t, err, "%s", out)
				assert.NotContains(t, string(out), ".zshenv")
				const interactive = `. "$ZDOTDIR/.zshenv"; . "$ZDOTDIR/.zshrc"`
				for _, profiles := range []string{`. "$ZDOTDIR/.zshenv"`, interactive, interactive + `; . "$ZDOTDIR/.zlogin"`} {
					cmd := exec.CommandContext(t.Context(), "sh", "-c", `PATH=$EMPTY_PATH; `+profiles+`; command -v sample`)
					out, err := cmd.CombinedOutput()
					require.NoError(t, err, "%s: %s", profiles, out)
					assert.Equal(t, f.target, strings.TrimSpace(string(out)), profiles)
				}
			}
		})
	}
}

func TestShellUnexportedZdotdir(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	// initial is the folder an exported ZDOTDIR names before .zshenv changes it.
	for _, tc := range []struct {
		name, initial, zshenv, tmpdir string
		// exits is set when .zshenv ends every zsh, so no new shell runs commands.
		exits bool
	}{
		{name: "unset"},
		{name: "redirected", initial: "initial"},
		{name: "descriptor 3 reused", zshenv: "exec 3>/dev/null\n"},
		{name: "print redefined", zshenv: "print() { :; }\n"},
		{name: "arguments replaced", zshenv: "set -- $HOME/notes\n"},
		{name: "builtin aliased", zshenv: "alias builtin=echo\n"},
		{name: "relative TMPDIR", tmpdir: "tmp", zshenv: "cd /\n"},
		{name: "exits", zshenv: "exit 0\n", exits: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, runtime.GOOS)
			start := f.home
			t.Setenv("ZDOTDIR", "") // Restores the caller's value after the test.
			if tc.initial == "" {
				require.NoError(t, os.Unsetenv("ZDOTDIR"))
			} else {
				start = filepath.Join(f.home, tc.initial)
				require.NoError(t, os.Mkdir(start, 0o755))
				t.Setenv("ZDOTDIR", start)
			}
			t.Setenv("SHELL", zsh)
			t.Setenv("SAMPLE_NO_MODIFY_PATH", "")
			t.Setenv("EMPTY_PATH", t.TempDir())
			cfg := filepath.Join(f.home, "cfg")
			require.NoError(t, os.Mkdir(cfg, 0o755))
			// The background program outlives zsh, holding every descriptor it was given.
			pids := filepath.Join(f.home, "pids")
			zshenv := "echo noise\n/bin/cat\n/bin/sleep 60 >/dev/null 2>&1 &!\necho $! >>$HOME/pids\nZDOTDIR=$HOME/cfg\n" + tc.zshenv
			require.NoError(t, os.WriteFile(filepath.Join(start, ".zshenv"), []byte(zshenv), 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(cfg, ".zshrc"), []byte("export PATH=$EMPTY_PATH\n"), 0o600))
			notes := filepath.Join(f.home, "notes")
			require.NoError(t, os.WriteFile(notes, []byte("keep\n"), 0o600))
			t.Cleanup(func() {
				_ = exec.CommandContext(context.WithoutCancel(t.Context()), "sh", "-c", `kill $(cat "$1")`, "sh", pids).Run()
			})
			cmd := shell(t, sample)
			if tc.tmpdir != "" {
				cmd.Dir = f.home
				require.NoError(t, os.Mkdir(filepath.Join(f.home, tc.tmpdir), 0o755))
				cmd.Env = append(cmd.Environ(), "TMPDIR="+tc.tmpdir)
			}
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, "%s", out)
			assert.NotContains(t, string(out), "No such file")
			data, err := os.ReadFile(notes)
			require.NoError(t, err)
			assert.Equal(t, "keep\n", string(data))

			modes := [][]string{{"-c"}, {"-i", "-c"}}
			if tc.exits {
				modes = nil
			}
			for _, mode := range modes {
				cmd := exec.CommandContext(t.Context(), zsh, append(mode, `command -v sample`)...)
				// The installer appends its folder, and macOS has its own sample program.
				cmd.Env = append(cmd.Environ(), "PATH="+os.Getenv("EMPTY_PATH"))
				out, err = cmd.Output()
				require.NoError(t, err, "%v: %s", mode, out)
				assert.Equal(t, "noise\n"+f.target, strings.TrimSpace(string(out)), mode)
			}
			// A dead process here means the installer outlasted its sleep.
			require.NoError(t, exec.CommandContext(t.Context(), "sh", "-c", `kill -0 $(cat "$1")`, "sh", pids).Run(),
				"the installer waited for a program .zshenv started")
		})
	}
}

func TestShellManualPath(t *testing.T) {
	const advice = "add that line to your shell's startup file"
	for _, tc := range []struct{ name, shell, optOut string }{
		{"opt out", "bash", "1"},
		{"unwritable profile", "bash", ""},
		{"other shell", "sh", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, runtime.GOOS)
			t.Setenv("SHELL", "/bin/"+tc.shell)
			t.Setenv("SAMPLE_NO_MODIFY_PATH", tc.optOut)
			profile := filepath.Join(f.home, ".bashrc")
			if tc.name == "unwritable profile" {
				// A directory can't be appended to, even by root.
				require.NoError(t, os.Mkdir(profile, 0o755))
			}
			out, err := shell(t, sample).CombinedOutput()
			require.NoError(t, err, "%s", out)
			if tc.name == "other shell" {
				assert.Contains(t, string(out), "In sh, ksh, and similar shells, run this line to use sample in this terminal, and add it to your shell's startup file for new terminals:\n  case ")
				assert.Contains(t, string(out), "In other shells, such as tcsh, add "+filepath.Dir(f.target)+" to PATH both in this terminal and in your shell's startup file.")
				assert.NotContains(t, string(out), advice)
				assert.NotContains(t, string(out), "To use sample in this terminal, run:")
			} else {
				assert.Contains(t, string(out), "To use sample in this terminal, run:")
				assert.NotContains(t, string(out), "tcsh")
				assert.Contains(t, string(out), advice)
			}
			if tc.name != "unwritable profile" {
				assert.NoFileExists(t, profile)
				assert.NoFileExists(t, filepath.Join(f.home, ".profile"))
			}
		})
	}
}

func TestShellMissingDownloader(t *testing.T) {
	fixture(t, runtime.GOOS)
	onlyTools(t, "sh", "uname", "mkdir", "mktemp", "grep", "cat", "rm")
	out, err := shell(t, sample).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "Neither curl nor wget is installed")
	assert.Contains(t, string(out), "Installation failed")
}

func TestShellPreservesSignedBinary(t *testing.T) {
	f := fixture(t, "darwin")
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "uname"), []byte(`#!/bin/sh
case "$1" in
    -s) echo Darwin ;;
    -m) echo `+runtime.GOARCH+` ;;
esac
`), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(bin, "codesign"), []byte(`#!/bin/sh
for arg do
    if [ "$arg" = -f ]; then force=yes; fi
    file=$arg
done
if [ "$force" = yes ]; then echo replaced > "$file"; fi
touch "$HOME/signing-attempt"
echo "already signed" >&2
exit 1
`), 0o755))
	out, err := shell(t, sample).CombinedOutput()
	require.NoError(t, err, "%s", out)
	assert.NotContains(t, string(out), "already signed")
	assert.FileExists(t, filepath.Join(f.home, "signing-attempt"))
	exe, err := os.Executable()
	require.NoError(t, err)
	want, err := os.ReadFile(exe)
	require.NoError(t, err)
	got, err := os.ReadFile(f.target)
	require.NoError(t, err)
	assert.True(t, bytes.Equal(want, got))
}

func TestShellMacOSAppleSiliconUnderRosetta(t *testing.T) {
	for _, tc := range []struct {
		name, sysctl, wantArch string
	}{
		{"apple silicon", "echo 1", "arm64"},
		{"intel mac", "echo 0", "amd64"},
		{"missing sysctl oid", "exit 1", "amd64"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixtureArch(t, "darwin", tc.wantArch)
			skipRetryDelay(t)
			bin := t.TempDir()
			t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "uname"), []byte(`#!/bin/sh
case "$1" in
    -s) echo Darwin ;;
    -m) echo x86_64 ;;
esac
`), 0o755))
			require.NoError(t, os.WriteFile(filepath.Join(bin, "sysctl"), []byte(`#!/bin/sh
if [ "$1" = -n ] && [ "$2" = hw.optional.arm64 ]; then
    `+tc.sysctl+`
    exit $?
fi
exit 1
`), 0o755))
			out, err := shell(t, sample).CombinedOutput()
			require.NoError(t, err, "%s", out)
			assert.Contains(t, string(out), "Downloading sample_1.2.3_darwin_"+tc.wantArch+".tar.gz")
			assert.FileExists(t, f.target)
		})
	}
}

func TestShellShadowedBinary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		setup    func(t *testing.T, f installerFixture, olderDir string) string
		wantWarn bool
	}{
		{
			name: "earlier copy in PATH",
			setup: func(t *testing.T, _ installerFixture, olderDir string) string {
				t.Helper()
				require.NoError(t, os.WriteFile(filepath.Join(olderDir, "sample"), []byte("#!/bin/sh\n"), 0o755))
				return olderDir + ":" + os.Getenv("PATH")
			},
			wantWarn: true,
		},
		{
			name: "later copy after install dir",
			setup: func(t *testing.T, f installerFixture, olderDir string) string {
				t.Helper()
				require.NoError(t, os.WriteFile(filepath.Join(olderDir, "sample"), []byte("#!/bin/sh\n"), 0o755))
				return filepath.Dir(f.target) + ":" + olderDir + ":" + os.Getenv("PATH")
			},
			wantWarn: false,
		},
		{
			name: "earlier symlink to installed binary",
			setup: func(t *testing.T, f installerFixture, olderDir string) string {
				t.Helper()
				require.NoError(t, os.Symlink(f.target, filepath.Join(olderDir, "sample")))
				return olderDir + ":" + os.Getenv("PATH")
			},
			wantWarn: false,
		},
		{
			name: "earlier directory with same name",
			setup: func(t *testing.T, f installerFixture, olderDir string) string {
				t.Helper()
				require.NoError(t, os.Mkdir(filepath.Join(olderDir, "sample"), 0o755))
				return olderDir + ":" + filepath.Dir(f.target) + ":" + os.Getenv("PATH")
			},
			wantWarn: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := fixture(t, runtime.GOOS)
			olderDir := t.TempDir()
			t.Setenv("PATH", tc.setup(t, f, olderDir))
			out, err := shell(t, sample).CombinedOutput()
			require.NoError(t, err, "%s", out)
			if tc.wantWarn {
				assert.Contains(t, string(out), filepath.Join(olderDir, "sample"))
				assert.Contains(t, string(out), "earlier in PATH")
			} else {
				assert.NotContains(t, string(out), "earlier in PATH")
			}
		})
	}
}
