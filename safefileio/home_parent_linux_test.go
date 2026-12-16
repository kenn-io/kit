package safefileio

import (
	"io"
	"io/fs"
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

		// The same folders under another spelling.
		respelled, err := OpenSecretFile("/." + dir + "/../" + filepath.Base(dir) + "/token")
		require.NoError(t, err)
		require.NoError(t, respelled.Close())

		_, err = OpenSecretFile(filepath.Join(dir, "shared", "token"))
		require.ErrorIs(t, err, ErrWritableParent)
		// A folder outside home stays refused, and so do writes under home.
		_, err = OpenSecretFile("/etc/passwd")
		require.ErrorContains(t, err, "parent etc is owned by another user")
		_, _, err = ResolveSecretPath(filepath.Join(dir, "token"))
		require.ErrorContains(t, err, "parent / is owned by another user")

		// systemd hosts link /var/run to /run, so the runtime directory stands in
		// for a home directory that a root-owned link leads to.
		linked := filepath.Join("/var/run/user", strconv.Itoa(os.Geteuid()))
		underLink := hiddenParentsOf(func() (string, error) { return linked, nil })
		_, err = trustedSecretPath(linked+"/.", uint32(os.Geteuid()), underLink)
		require.NoError(t, err)
		_, err = trustedSecretPath("/etc/passwd", uint32(os.Geteuid()), underLink)
		require.ErrorContains(t, err, "parent etc is owned by another user")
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
	const user, hidden = 1000, 65534
	child := ownedInfo{mode: 0o600, uid: user}
	for _, tc := range []struct {
		name     string
		mode     os.FileMode
		accepted bool
		wantErr  string
	}{
		{"owner write", 0o755, true, ""},
		{"group write", 0o775, true, ErrWritableParent.Error()},
		{"sticky shared write", 0o777 | os.ModeSticky, true, ErrWritableParent.Error()},
		{"owner not accepted", 0o755, false, "owned by another user"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := requireSecretParent(ownedInfo{mode: os.ModeDir | tc.mode, uid: hidden}, child, user, "token",
				func(fs.FileInfo, string) bool { return tc.accepted })
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

// The fixture belongs to this user, and the walk runs for another one, so every
// fixture folder has an owner that is neither root nor the walking user.
func TestHomeParentsAreFoldersThatCanRedirectHome(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root is always a visible owner")
	}
	owner := uint32(os.Geteuid())
	hidden := func(uid uint32) bool { return uid == owner }
	// Other users can write to the system temp directory, which ends the walk.
	account, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	require.NoError(t, err)
	root, err := os.MkdirTemp(account.HomeDir, ".kit-home-parent-test-*") //nolint:usetesting // must have no shared parent
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, os.RemoveAll(root)) })
	for _, dir := range []string{"data/a/child", "data/other/nested", "shared/a"} {
		require.NoError(t, os.MkdirAll(filepath.Join(root, dir), 0o700))
	}
	require.NoError(t, os.Chmod(filepath.Join(root, "shared"), 0o770))
	for link, target := range map[string]string{
		"direct":     "data",
		"chain":      "direct",
		"slash":      filepath.Join(root, "data/a") + "/",
		"crossing":   "data/other/../a",
		"descending": "data/a/child/..",
	} {
		require.NoError(t, os.Symlink(target, filepath.Join(root, link)))
	}

	all := []string{"data", "data/a", "data/a/child", "data/other", "direct", "chain", "slash", "crossing", "descending"}
	for _, tc := range []struct {
		home string
		want []string
	}{
		{"data/a", []string{"data"}},
		{"data/a/", []string{"data"}},
		{"direct/a", []string{"data", "direct"}},
		{"chain/a", []string{"data", "direct", "chain"}},
		{"slash", []string{"data", "slash"}},
		{"crossing", []string{"data", "crossing"}},
		{"descending", []string{"data", "descending"}},
		{"shared/a", nil},
		{"absent/a", nil},
	} {
		t.Run(tc.home, func(t *testing.T) {
			parents := homeParents(root+"/"+tc.home, owner+1, hidden)
			var got []string
			for _, name := range all {
				info, err := os.Lstat(filepath.Join(root, name))
				require.NoError(t, err)
				if isOneOf(info, parents) {
					got = append(got, name)
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
	assert.Empty(t, homeParents(root+"/data/a", owner+1, func(uint32) bool { return false }),
		"a visible owner is never accepted")
}
