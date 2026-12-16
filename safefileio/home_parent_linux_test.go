package safefileio

import (
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const homeSecretUnitEnv = "KIT_TEST_HOME_SECRET_UNIT"

// This test runs itself inside a sandboxed user unit, where the kernel hides
// the owner of / and of the folder that holds home directories.
func TestOpenSecretFileUnderHomeInSandboxedUserUnit(t *testing.T) {
	if dir := os.Getenv(homeSecretUnitEnv); dir != "" {
		info, err := os.Stat("/")
		require.NoError(t, err)
		require.NotZero(t, info.Sys().(*syscall.Stat_t).Uid, "the unit must hide root")

		file, err := OpenSecretFile(filepath.Join(dir, "token"))
		require.NoError(t, err)
		defer func() { _ = file.Close() }()
		got, err := io.ReadAll(file)
		require.NoError(t, err)
		assert.Equal(t, "home-secret", string(got))

		_, err = OpenSecretFile(filepath.Join(dir, "shared", "token"))
		require.ErrorIs(t, err, ErrWritableParent)
		// A folder outside home stays refused, and so do writes under home.
		_, err = OpenSecretFile("/etc/passwd")
		require.ErrorContains(t, err, "parent etc is owned by another user")
		_, _, err = ResolveSecretPath(filepath.Join(dir, "token"))
		require.ErrorContains(t, err, "parent / is owned by another user")
		return
	}
	if os.Geteuid() == 0 {
		t.Skip("needs a regular user's systemd manager")
	}
	if err := exec.CommandContext(t.Context(), "systemctl", "--user", "show-environment").Run(); err != nil {
		t.Skipf("no systemd user manager: %v", err)
	}
	account, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	require.NoError(t, err)
	// The rule applies to the account's real home directory, so the fixture
	// cannot live under t.TempDir.
	dir, err := os.MkdirTemp(account.HomeDir, ".kit-secret-test-*") //nolint:usetesting // must be under home
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(dir)) })
	shared := filepath.Join(dir, "shared")
	require.NoError(t, os.Mkdir(shared, 0o700))
	for _, parent := range []string{dir, shared} {
		require.NoError(t, os.WriteFile(filepath.Join(parent, "token"), []byte("home-secret"), 0o600))
	}
	require.NoError(t, os.Chmod(shared, 0o770))

	binary, err := os.Executable()
	require.NoError(t, err)
	out, err := exec.CommandContext(t.Context(), "systemd-run", "--user", "--quiet", "--collect", "--wait", "--pipe",
		"--property=ProtectSystem=strict", "--setenv="+homeSecretUnitEnv+"="+dir,
		"--", binary, "-test.run=^"+t.Name()+"$", "-test.v",
	).CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "--- PASS: "+t.Name())
}

func TestHiddenSecretParentMustDenySharedWrite(t *testing.T) {
	const hidden = 65534
	child := ownedInfo{mode: 0o600, uid: uint32(os.Geteuid())}
	for _, tc := range []struct {
		name     string
		mode     os.FileMode
		accepted bool
		wantErr  string
	}{
		{"private owner write", 0o755, true, ""},
		{"group write", 0o775, true, "/home"},
		{"sticky shared write", 0o777 | os.ModeSticky, true, "/home"},
		{"owner not accepted", 0o755, false, "owned by another user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := requireSecretParent("/home", ownedInfo{mode: os.ModeDir | tc.mode, uid: hidden}, child,
				func(path string, uid uint32) bool { return tc.accepted && path == "/home" && uid == hidden })
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestIsParentOfHome(t *testing.T) {
	for _, tc := range []struct {
		path, home string
		want       bool
	}{
		{"/", "/home/a", true},
		{"/home", "/home/a", true},
		{"/var/home", "/var/home/a", true},
		{"/home/a", "/home/a", false},
		{"/home/a", "/home/a/", false},
		{"/home/a/..", "/home/a", false},
		{"/home/b", "/home/a", false},
		{"/hom", "/home/a", false},
		{"/srv", "/home/a", false},
		{"/", "/", false},
		{"/", "", false},
		{"/", "relative", false},
	} {
		assert.Equal(t, tc.want, isParentOf(tc.path, tc.home), "%q above %q", tc.path, tc.home)
	}
}

func TestVisibleNamespaceHasNoHiddenHomeParent(t *testing.T) {
	data, err := os.ReadFile("/proc/self/uid_map")
	require.NoError(t, err)
	users, err := parseUIDMap(string(data))
	require.NoError(t, err)
	if !users.contains(0) {
		t.Skip("this namespace hides root")
	}
	assert.False(t, hiddenHomeParent("/", 65534))
}
