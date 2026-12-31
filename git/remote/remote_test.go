package gitremote

import (
	"fmt"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestClonePathRejectsTraversalAndSeparators(t *testing.T) {
	tests := []Identity{
		{Host: "", Owner: "acme", Name: "widget"},
		{Host: "github.com", Owner: "", Name: "widget"},
		{Host: "github.com", Owner: "acme/../evil", Name: "widget"},
		{Host: "github.com", Owner: "/acme", Name: "widget"},
		{Host: "github.com", Owner: `acme\evil`, Name: "widget"},
		{Host: "github.com", Owner: "acme", Name: "nested/widget"},
	}
	for _, id := range tests {
		if _, err := ClonePath(t.TempDir(), id); err == nil {
			require.FailNow(t, fmt.Sprintf("ClonePath(%+v) succeeded, want error", id))
		}
	}
}

func TestClonePathPartitionsByHost(t *testing.T) {
	base := t.TempDir()
	path, err := ClonePath(base, Identity{Host: "github.com", Owner: "acme", Name: "widget"})
	if err != nil {
		require.FailNow(t, err.Error())
	}
	want := filepath.Join(base, "github.com", "acme", "widget.git")
	if path != want {
		require.FailNow(t, fmt.Sprintf("path = %q, want %q", path, want))
	}
}

func TestValidateRemoteIdentity(t *testing.T) {
	require := require.New(t)
	id := Identity{Host: "github.com", Owner: "acme", Name: "widget"}
	if err := ValidateRemoteIdentity(id, "git@github.com:acme/widget.git"); err != nil {
		require.FailNow(err.Error())
	}
	if err := ValidateRemoteIdentity(id, "https://evil.example.com/acme/widget.git"); err == nil {
		require.FailNow("expected host mismatch")
	}
	if err := ValidateRemoteIdentity(id, "https://github.com/other/widget.git"); err == nil {
		require.FailNow("expected repo mismatch")
	}
	if err := ValidateRemoteIdentity(id, "/tmp/widget.git"); err != nil {
		require.FailNow(fmt.Sprintf("local paths should be accepted: %v", err))
	}
}

func TestCloneURLIdentityNormalizesHostAndPreservesRepoCase(t *testing.T) {
	assert := assert.New(t)
	assert.Equal("example.com/Acme/Widget",
		CloneURLIdentity("https://EXAMPLE.com:443/Acme/Widget.git"),
	)
	assert.Equal("2001:db8::1/Acme/Widget",
		CloneURLIdentity("https://[2001:db8::1]:443/Acme/Widget.git"),
	)
	assert.NotEqual(CloneURLIdentity("ssh://example.com/Acme/Widget.git"),
		CloneURLIdentity("ssh://example.com:443/Acme/Widget.git"),
	)
	assert.Equal("/tmp/Widget.git", CloneURLIdentity(" /tmp/Widget.git "))
}

func TestValidateRemoteHostRejectsAmbiguousAuthorities(t *testing.T) {
	id := Identity{Host: "github.com", Owner: "acme", Name: "widget"}
	invalid := []string{
		"ssh://a%40other.example%2F@github.com/acme/widget.git",
		"ssh://github.com#@other.example/acme/widget.git",
		"ssh://github.com?@other.example/acme/widget.git",
		"ssh://-oProxyCommand=id@github.com/acme/widget.git",
		"ssh://-github.com/acme/widget.git",
		"-oProxyCommand=id:acme/widget.git",
		"https://github.com/acme/widget.git#frag",
	}
	for _, raw := range invalid {
		t.Run(raw, func(t *testing.T) {
			require.Error(t, ValidateRemoteHost(id.Host, raw))
			require.Error(t, ValidateRemoteIdentity(id, raw))
		})
	}

	valid := []string{
		"https://github.com/acme/widget.git",
		"ssh://git@github.com/acme/widget.git",
		"git@github.com:acme/widget.git",
		"/tmp/widget.git",
	}
	for _, raw := range valid {
		t.Run("valid/"+raw, func(t *testing.T) {
			require.NoError(t, ValidateRemoteHost(id.Host, raw))
			require.NoError(t, ValidateRemoteIdentity(id, raw))
		})
	}
	require.NoError(t, ValidateRemoteHost("github.com:22", "ssh://git@github.com:22/acme/widget.git"))
}

func TestValidateRemoteHostDefaultPorts(t *testing.T) {
	tests := []struct {
		name         string
		expectedHost string
		remoteURL    string
		wantErr      bool
	}{
		{
			name:         "ssh explicit default port 22",
			expectedHost: "forge.invalid",
			remoteURL:    "ssh://git@forge.invalid:22/acme/widget.git",
		},
		{
			name:         "git+ssh explicit default port 22",
			expectedHost: "forge.invalid",
			remoteURL:    "git+ssh://git@forge.invalid:22/acme/widget.git",
		},
		{
			name:         "http explicit default port 80",
			expectedHost: "forge.invalid",
			remoteURL:    "http://forge.invalid:80/acme/widget.git",
		},
		{
			name:         "git explicit default port 9418",
			expectedHost: "forge.invalid",
			remoteURL:    "git://forge.invalid:9418/acme/widget.git",
		},
		{
			name:         "ipv6 ssh explicit default port 22",
			expectedHost: "[2001:db8::1]",
			remoteURL:    "ssh://git@[2001:db8::1]:22/acme/widget.git",
		},
		{
			name:         "ssh on port 443 is not default",
			expectedHost: "forge.invalid",
			remoteURL:    "ssh://git@forge.invalid:443/acme/widget.git",
			wantErr:      true,
		},
		{
			name:         "ssh non-default port rejected",
			expectedHost: "forge.invalid",
			remoteURL:    "ssh://git@forge.invalid:2222/acme/widget.git",
			wantErr:      true,
		},
		{
			name:         "ssh non-default port matched explicitly",
			expectedHost: "forge.invalid:2222",
			remoteURL:    "ssh://git@forge.invalid:2222/acme/widget.git",
		},
		{
			name:         "https rejected when expected host pins port 22",
			expectedHost: "forge.invalid:22",
			remoteURL:    "https://forge.invalid/acme/widget.git",
			wantErr:      true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateRemoteHost(tt.expectedHost, tt.remoteURL)
			idErr := ValidateRemoteIdentity(
				Identity{Host: tt.expectedHost, Owner: "acme", Name: "widget"},
				tt.remoteURL,
			)
			if tt.wantErr {
				require.Error(t, err)
				require.Error(t, idErr)
				return
			}
			require.NoError(t, err)
			require.NoError(t, idErr)
		})
	}
}

func TestIsLocalAndValidateRemoteHostFileForms(t *testing.T) {
	id := Identity{Host: "github.com", Owner: "acme", Name: "widget"}
	nonLocal := []string{
		"file:srv/x.git",
		"file:/tmp/x.git",
		"file:C:/tmp/x.git",
		"FILE:srv/x.git",
		"FILE:///tmp/x.git",
	}
	for _, raw := range nonLocal {
		t.Run("non-local/"+raw, func(t *testing.T) {
			assert.False(t, IsLocal(raw))
			require.Error(t, ValidateRemoteHost(id.Host, raw))
			require.Error(t, ValidateRemoteIdentity(id, raw))
		})
	}
	require.NoError(t, ValidateRemoteHost("file", "file:srv/x.git"))

	local := []string{
		"file:///tmp/x.git",
		"file://localhost/tmp/x.git",
		"file://C:/tmp/x.git",
		"/tmp/x.git",
		"./dir:1/x.git",
	}
	for _, raw := range local {
		t.Run("local/"+raw, func(t *testing.T) {
			assert.True(t, IsLocal(raw))
			require.NoError(t, ValidateRemoteHost(id.Host, raw))
			require.NoError(t, ValidateRemoteIdentity(id, raw))
		})
	}

	windowsForms := []struct {
		raw       string
		onUnix    bool
		onWindows bool
	}{
		{raw: `C:\repo.git`, onUnix: false, onWindows: true},
		{raw: `C:/repo.git`, onUnix: false, onWindows: true},
		{raw: `C:repo.git`, onUnix: false, onWindows: true},
		{raw: `\\server\share\repo.git`, onUnix: true, onWindows: true},
		{raw: `C::repo.git`, onUnix: false, onWindows: false},
		{raw: `C:foo:bar`, onUnix: false, onWindows: false},
		{raw: `file:C:/repo.git`, onUnix: false, onWindows: false},
		{raw: `file://C:/repo.git`, onUnix: true, onWindows: true},
	}
	for _, tc := range windowsForms {
		t.Run("windows-form/"+tc.raw, func(t *testing.T) {
			assert.Equal(t, tc.onUnix, isLocalRemote(tc.raw, "linux"))
			assert.Equal(t, tc.onWindows, isLocalRemote(tc.raw, "windows"))
		})
	}
	if runtime.GOOS == "windows" {
		require.NoError(t, ValidateRemoteHost(id.Host, `C:/acme/widget.git`))
	} else {
		require.Error(t, ValidateRemoteHost(id.Host, `C:/acme/widget.git`))
		require.Error(t, ValidateRemoteHost(id.Host, `C:\acme\widget.git`))
	}
}

func TestValidationErrorsHidePasswords(t *testing.T) {
	id := Identity{Host: "example.com", Owner: "acme", Name: "widget"}
	for _, remoteURL := range []string{
		"https://example.com/secret@example.com/acme/widget",
		"https://alice:123/secret@example.com/acme/widget",
		"https://-secret/x@example.com/acme/widget",
		"https://alice:secret@example.com/acme/other",
	} {
		err := ValidateRemoteIdentity(id, remoteURL)
		require.ErrorContains(t, err, "https://xxxxx@example.com/acme/", remoteURL)
		require.NotContains(t, err.Error(), "secret", remoteURL)
		require.NotContains(t, err.Error(), "alice", remoteURL)
	}
}
