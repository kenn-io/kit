package secretref_test

import (
	"os"
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/secretref"
)

const credentialUnitEnv = "KIT_TEST_CREDENTIAL_UNIT"

// This test runs itself inside a sandboxed user unit that holds credentials.
func TestResolveCredentialInUserUnit(t *testing.T) {
	if os.Getenv(credentialUnitEnv) != "" {
		secret, err := secretref.Ref{Credential: "token"}.Resolve()
		require.NoError(t, err)
		assert.Equal(t, secretref.Secret{Value: " unit-secret", Source: "credential:token"}, secret)
		_, err = secretref.Ref{Credential: "blank"}.Resolve()
		require.ErrorContains(t, err, "credential is empty")
		_, err = secretref.Ref{Credential: "absent"}.Resolve()
		require.ErrorContains(t, err, "credential is missing")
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
		"--property=ProtectSystem=strict",
		`--property=SetCredential=token: unit-secret\r\n`, `--property=SetCredential=blank:\n`,
		"--setenv="+credentialUnitEnv+"=1",
		"--", binary, "-test.run=^"+t.Name()+"$", "-test.v",
	).CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "--- PASS: "+t.Name())
}

func TestResolveCredentialOutsideUserService(t *testing.T) {
	t.Setenv("CREDENTIALS_DIRECTORY", privateTempDir(t))
	_, err := secretref.Ref{Credential: "token"}.Resolve()
	var source *secretref.SourceError
	require.ErrorAs(t, err, &source)
	assert.Equal(t, secretref.SourceError{
		Source: "credential:token", Reason: "credential is unavailable or its directory is untrusted",
	}, *source)
}
