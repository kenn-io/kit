package workflowretry

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// jwtExpired is the page a CDN returns, with status 618, for a release
// download whose signed redirect has already expired.
const jwtExpired = "<html><head><title>618 jwt:expired</title></head></html>"

func TestKitDownload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix shell paths")
	}
	for _, tool := range []string{"bash", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(err)
		}
	}
	sum := sha256.Sum256([]byte("complete body"))
	digest := hex.EncodeToString(sum[:])
	type response struct {
		status int
		body   string
	}
	cutShort := response{http.StatusOK, "partial"}
	complete := response{http.StatusOK, "complete body"}
	for _, tt := range []struct {
		name, digest, want string
		responses          []response
		bareName, fails    bool
		attempts           int32
		sleeps             string
	}{
		{name: "cut short then complete", responses: []response{cutShort, complete}, want: "complete body", attempts: 2, sleeps: "10\n"},
		{name: "always fails", responses: []response{cutShort}, want: "original", fails: true, attempts: 5, sleeps: "10\n20\n30\n40\n"},
		{name: "run by bare name", responses: []response{cutShort, complete}, want: "complete body", bareName: true, attempts: 2, sleeps: "10\n"},
		{name: "expired redirect then complete", responses: []response{{618, jwtExpired}, complete}, want: "complete body", attempts: 2, sleeps: "10\n"},
		{name: "error page served as success", digest: digest, responses: []response{{http.StatusOK, jwtExpired}, complete}, want: "complete body", attempts: 2, sleeps: "10\n"},
		{name: "uppercase digest", digest: strings.ToUpper(digest), responses: []response{complete}, want: "complete body", attempts: 1},
		{name: "digest never matches", digest: digest, responses: []response{{http.StatusOK, "other bytes!!"}}, want: "original", fails: true, attempts: 5, sleeps: "10\n20\n30\n40\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := int(attempts.Add(1))
				resp := tt.responses[min(n, len(tt.responses))-1]
				// A cut-short body declares the complete length.
				w.Header().Set("Content-Length", "13")
				if resp.body != "partial" {
					w.Header().Set("Content-Length", strconv.Itoa(len(resp.body)))
				}
				w.WriteHeader(resp.status)
				_, _ = w.Write([]byte(resp.body))
			}))
			defer server.Close()
			dir := t.TempDir()
			sleeps := filepath.Join(dir, "sleeps")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "sleep"), []byte("#!/usr/bin/env bash\nprintf '%s\\n' \"$1\" >> \"$SLEEP_LOG\"\n"), 0o700))
			dest := filepath.Join(dir, "artifact")
			require.NoError(t, os.WriteFile(dest, []byte("original"), 0o644))
			args := []string{server.URL, dest}
			if tt.digest != "" {
				args = append(args, tt.digest)
			}
			cmd := exec.CommandContext(t.Context(), "../../.github/actions/kit-retry/kit-download", args...)
			if tt.bareName {
				cmd = exec.CommandContext(t.Context(), "bash", append([]string{"kit-download"}, args...)...)
				cmd.Dir = "../../.github/actions/kit-retry"
			}
			cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "SLEEP_LOG="+sleeps)
			out, err := cmd.CombinedOutput()
			assert.Equal(t, tt.fails, err != nil, "%s", out)
			assert.Equal(t, tt.attempts, attempts.Load())
			body, err := os.ReadFile(dest)
			require.NoError(t, err)
			assert.Equal(t, tt.want, string(body))
			recorded, err := os.ReadFile(sleeps)
			if tt.sleeps == "" {
				require.ErrorIs(t, err, os.ErrNotExist)
			} else {
				require.NoError(t, err)
				assert.Equal(t, tt.sleeps, string(recorded))
			}
			parts, err := filepath.Glob(dest + ".part.*")
			require.NoError(t, err)
			assert.Empty(t, parts)
		})
	}
}

func TestKitDownloadInvalidUsage(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires Unix shell paths")
	}
	for _, args := range [][]string{{"URL"}, {"URL", "dest", "sum", "extra"}} {
		cmd := exec.CommandContext(t.Context(), "../../.github/actions/kit-retry/kit-download", args...)
		err := cmd.Run()
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit)
		assert.Equal(t, 2, exit.ExitCode())
	}
}
