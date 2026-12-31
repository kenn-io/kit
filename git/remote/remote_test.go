package gitremote

import (
	"fmt"
	"path/filepath"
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
		"file:srv/widget.git",
		"ssh://git@github.com:2222/acme/widget.git",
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
		"ssh://git@github.com:22/acme/widget.git",
		"git@github.com:acme/widget.git",
		"/tmp/widget.git",
		"file:///tmp/widget.git",
	}
	for _, raw := range valid {
		t.Run("valid/"+raw, func(t *testing.T) {
			require.NoError(t, ValidateRemoteHost(id.Host, raw))
			require.NoError(t, ValidateRemoteIdentity(id, raw))
		})
	}
	require.NoError(t, ValidateRemoteHost("github.com:22", "ssh://git@github.com:22/acme/widget.git"))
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
