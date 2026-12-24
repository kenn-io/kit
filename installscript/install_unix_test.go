//go:build unix

package installscript_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/installscript"
)

func shell(t *testing.T, settings string, args ...string) *exec.Cmd {
	t.Helper()
	script, _, err := installscript.Render([]byte(settings))
	require.NoError(t, err)
	cmd := exec.CommandContext(t.Context(), "sh", args...)
	cmd.Stdin = bytes.NewReader(script)
	return cmd
}

func TestShellUpgrade(t *testing.T) {
	f := fixture(t, false)
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("SAMPLE_NO_MODIFY_PATH", "")
	f.upgrade(t, func() *exec.Cmd { return shell(t, sample) })
	for _, name := range []string{".bashrc", ".profile"} {
		cmd := exec.CommandContext(t.Context(), "bash", "--noprofile", "--norc", "-c", `source "$1"; command -v sample`, "bash", filepath.Join(f.home, name))
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		assert.Equal(t, f.target, strings.TrimSpace(string(out)))
	}
	require.NoError(t, os.WriteFile(f.sums, []byte(strings.Repeat("0", 64)+"  "+f.filename), 0o600))
	before, err := os.Stat(f.target)
	require.NoError(t, err)
	out, err := shell(t, allOptions).CombinedOutput()
	require.Error(t, err)
	assert.Contains(t, string(out), "Checksum mismatch")
	after, err := os.Stat(f.target)
	require.NoError(t, err)
	assert.True(t, os.SameFile(before, after))
}

func TestShellOptions(t *testing.T) {
	out, err := shell(t, allOptions, "-n").CombinedOutput()
	require.NoError(t, err, "%s", out)
	f := fixture(t, false)
	f.clash(t, shell(t, allOptions))
}

func TestShellProfiles(t *testing.T) {
	f := fixture(t, false)
	t.Setenv("ZDOTDIR", f.home)
	t.Setenv("SAMPLE_NO_MODIFY_PATH", "")
	require.NoError(t, os.WriteFile(f.sums, nil, 0o600))
	for _, tc := range []struct{ shell, mode, profile, line string }{
		{"zsh", "skippable", ".zshenv", "export PATH="},
		{"fish", "optional", ".config/fish/config.fish", "fish_add_path --append --path "},
		{"bash", "none", ".bashrc", "export PATH="},
	} {
		t.Run(tc.shell, func(t *testing.T) {
			t.Setenv("SHELL", "/bin/"+tc.shell)
			t.Setenv("SAMPLE_SKIP_CHECKSUM", "yes")
			out, err := shell(t, sample+"unix: {checksum: "+tc.mode+"}").CombinedOutput()
			require.NoError(t, err, "%s", out)
			if tc.mode == "optional" {
				assert.Contains(t, string(out), "integrity not verified")
			}
			data, err := os.ReadFile(filepath.Join(f.home, tc.profile))
			require.NoError(t, err)
			assert.Contains(t, string(data), tc.line)
			assert.Contains(t, string(data), f.home)
		})
	}
}
