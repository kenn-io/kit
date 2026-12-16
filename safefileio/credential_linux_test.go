package safefileio

import (
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

const credentialUnitEnv = "KIT_TEST_CREDENTIAL_UNIT"

// This test runs itself inside a sandboxed user unit, where the kernel hides
// the owner of /, /run, and /run/user.
func TestOpenCredentialInSandboxedUserUnit(t *testing.T) {
	if os.Getenv(credentialUnitEnv) != "" {
		info, err := os.Stat("/")
		require.NoError(t, err)
		require.NotZero(t, info.Sys().(*syscall.Stat_t).Uid, "the unit must hide root")
		path := filepath.Join(os.Getenv("CREDENTIALS_DIRECTORY"), "token")
		_, err = OpenSecretFile(path)
		require.ErrorContains(t, err, "owned by another user")

		file, err := OpenCredential("token")
		require.NoError(t, err)
		defer func() { _ = file.Close() }()
		got, err := io.ReadAll(file)
		require.NoError(t, err)
		assert.Equal(t, "unit-secret", string(got))
		_, err = OpenCredential("absent")
		require.ErrorIs(t, err, fs.ErrNotExist)
		return
	}
	if os.Geteuid() == 0 {
		t.Skip("needs a regular user's systemd manager")
	}
	if err := exec.CommandContext(t.Context(), "systemctl", "--user", "show-environment").Run(); err != nil {
		t.Skipf("no systemd user manager: %v", err)
	}
	binary, err := os.Executable()
	require.NoError(t, err)
	out, err := exec.CommandContext(t.Context(), "systemd-run", "--user", "--quiet", "--collect", "--wait", "--pipe",
		"--property=ProtectSystem=strict", "--property=SetCredential=token:unit-secret",
		"--setenv="+credentialUnitEnv+"=1",
		"--", binary, "-test.run=^"+t.Name()+"$", "-test.v",
	).CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "--- PASS: "+t.Name())
}

func TestOpenCredentialRefusesUntrustedSelectors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root is refused before the selectors are read")
	}
	own := "/run/user/" + strconv.Itoa(os.Geteuid()) + "/credentials/"
	t.Setenv("CREDENTIALS_DIRECTORY", own+"kit-absent.service")
	for _, name := range []string{"", ".", "..", "../token", "dir/token", "/etc/passwd", "a\x00b"} {
		_, err := OpenCredential(name)
		require.ErrorContains(t, err, "single file name", name)
	}
	for _, dir := range []string{
		"",
		own,
		own + "..",
		own + "unit/nested",
		own + "../unit",
		"/run/user/" + strconv.Itoa(os.Geteuid()+1) + "/credentials/unit",
		"/run/credentials/unit",
		t.TempDir(),
	} {
		t.Setenv("CREDENTIALS_DIRECTORY", dir)
		_, err := OpenCredential("token")
		require.ErrorContains(t, err, "CREDENTIALS_DIRECTORY", dir)
	}
}

func TestOpenUserCredentialChecksEveryEntry(t *testing.T) {
	euid := uint32(os.Geteuid())
	user := filepath.Join("run", "user", strconv.Itoa(os.Geteuid()))
	unit := filepath.Join(user, "credentials", "app.service")
	token := filepath.Join(unit, "token")
	chmod := func(path string, mode fs.FileMode) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			t.Helper()
			require.NoError(t, os.Chmod(filepath.Join(root, path), mode))
		}
	}
	// Move the entry aside and leave a link to it in its place.
	link := func(path string) func(*testing.T, string) {
		return func(t *testing.T, root string) {
			t.Helper()
			entry := filepath.Join(root, path)
			require.NoError(t, os.Rename(entry, entry+".real"))
			require.NoError(t, os.Symlink(filepath.Base(entry)+".real", entry))
		}
	}
	trusted := func(uint32) bool { return true }
	for _, tc := range []struct {
		name        string
		change      func(*testing.T, string)
		systemOwner func(uint32) bool
		wantErr     error
		wantText    string
	}{
		{name: "trusted", systemOwner: trusted},
		{name: "untrusted system owner", systemOwner: func(uint32) bool { return false }, wantText: "untrusted owner"},
		{name: "writable root", change: chmod(".", 0o777), systemOwner: trusted, wantErr: ErrWritableParent},
		{name: "writable run", change: chmod("run", 0o775), systemOwner: trusted, wantErr: ErrWritableParent},
		{name: "sticky run user", change: chmod("run/user", 0o777|os.ModeSticky), systemOwner: trusted, wantErr: ErrWritableParent},
		{name: "writable runtime directory", change: chmod(user, 0o770), systemOwner: trusted, wantErr: ErrWritableParent},
		{name: "writable unit directory", change: chmod(unit, 0o770), systemOwner: trusted, wantErr: ErrWritableParent},
		{name: "linked run user", change: link("run/user"), systemOwner: trusted, wantErr: unix.ENOTDIR},
		{name: "linked unit directory", change: link(unit), systemOwner: trusted, wantErr: unix.ENOTDIR},
		{name: "linked credential", change: link(token), systemOwner: trusted, wantErr: unix.ELOOP},
		{name: "readable credential", change: chmod(token, 0o444), systemOwner: trusted, wantText: "must be private"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := privateTempDir(t)
			require.NoError(t, os.MkdirAll(filepath.Join(dir, unit), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(dir, token), []byte("secret"), 0o400))
			if tc.change != nil {
				tc.change(t, dir)
			}
			root, err := openSecretDirectory(dir)
			require.NoError(t, err)
			defer func() { _ = root.Close() }()

			file, err := openUserCredential(root, "app.service", "token", euid, tc.systemOwner)
			if tc.wantErr != nil || tc.wantText != "" {
				require.Error(t, err)
				assert.Nil(t, file)
				if tc.wantErr != nil {
					require.ErrorIs(t, err, tc.wantErr)
				}
				require.ErrorContains(t, err, tc.wantText)
				return
			}
			require.NoError(t, err)
			got, err := io.ReadAll(file)
			require.NoError(t, err)
			assert.Equal(t, "secret", string(got))
			require.NoError(t, file.Close())
		})
	}
}

func TestOpenCredentialRefusesPrivilegeGainedOnExec(t *testing.T) {
	page := [2]uintptr{unix.AT_PAGESZ, 4096}
	require.NoError(t, refuseSecureExecution([][2]uintptr{page, {unix.AT_SECURE, 0}}))
	require.ErrorContains(t, refuseSecureExecution([][2]uintptr{page, {unix.AT_SECURE, 1}}), "gained privileges")
	require.ErrorContains(t, refuseSecureExecution([][2]uintptr{page}), "unknown")
}

func TestCredentialRefusesRootOwnedFileThatSecretFilesAccept(t *testing.T) {
	root := ownedInfo{mode: 0o444, uid: 0}
	require.NoError(t, validateSecretInfo(root, 1000))
	require.ErrorContains(t, validateCredentialInfo(root, 1000), "not owned by the effective user")
	require.NoError(t, validateCredentialInfo(ownedInfo{mode: 0o400, uid: 1000}, 1000))
}

func TestUIDMapDecidesWhichOwnersMayBeRoot(t *testing.T) {
	const (
		host      = "         0          0 4294967295\n"
		sandbox   = "      1000       1000          1\n"
		overflow  = sandbox + "     65534      65534          1\n"
		container = "         0     100000       1000\n"
	)
	for _, tc := range []struct {
		name   string
		uidMap string
		uid    uint32
		want   bool
	}{
		{"host root", host, 0, true},
		{"host nobody", host, 65534, false},
		{"host user", host, 1000, false},
		{"sandbox hidden owner", sandbox, 65534, true},
		{"sandbox user", sandbox, 1000, false},
		{"mapped nobody", overflow, 65534, false},
		{"container hidden owner", container, 65534, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			users, err := parseUIDMap(tc.uidMap)
			require.NoError(t, err)
			assert.Equal(t, tc.want, users.mayBeRoot(tc.uid))
		})
	}
	for _, data := range []string{"", "0 0\n", "a b c\n"} {
		_, err := parseUIDMap(data)
		require.Error(t, err, data)
	}
}
