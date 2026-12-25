package daemon_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
)

func TestStartupError(t *testing.T) {
	const earlier = "Error: an earlier attempt failed\n"
	tests := []struct {
		name    string
		earlier string
		attempt string
		want    string
	}{
		{
			name: "taken port without the following hint",
			attempt: "Error: listen tcp 127.0.0.1:8080: bind: address already in use\n" +
				"hint: run 'msgvault daemon status'\n",
			want: "Error: listen tcp 127.0.0.1:8080: bind: address already in use",
		},
		{
			name:    "earlier attempt's error is not returned",
			earlier: earlier,
			attempt: "Error: this attempt failed\n",
			want:    "Error: this attempt failed",
		},
		{
			name:    "silent attempt after an earlier error",
			earlier: earlier,
			attempt: "",
		},
		{
			name:    "later lines are kept up to a hint",
			attempt: "starting\nError: invalid config:\n  line 3: bad port\n  hint: fix the file\nstopped\n",
			want:    "Error: invalid config:\n  line 3: bad port",
		},
		{
			name:    "last of two errors",
			attempt: "Error: first\nmore\nhint: retry\nError: second\n",
			want:    "Error: second",
		},
		{
			name:    "CRLF endings and no final newline",
			attempt: "Error: cannot open database\r\nfile is not a database",
			want:    "Error: cannot open database\nfile is not a database",
		},
		{
			name:    "fatal log record",
			attempt: `time=2026-01-02T03:04:05Z level=ERROR msg=fatal err="open database: file is not a database"` + "\n",
			want:    `time=2026-01-02T03:04:05Z level=ERROR msg=fatal err="open database: file is not a database"`,
		},
		{
			name:    "non-fatal error record",
			attempt: `time=2026-01-02T03:04:05Z level=ERROR msg="sync failed" err=timeout` + "\n",
		},
		{
			name:    "fatal record quoted in an attribute",
			attempt: `time=2026-01-02T03:04:05Z level=INFO msg=replay line="time=x level=ERROR msg=fatal err=old"` + "\n",
		},
		{
			name:    "progress only",
			attempt: "starting\nmigrating database\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.log")
			require.NoError(t, os.WriteFile(path, []byte(tt.earlier+tt.attempt), 0o600))

			got, err := daemon.StartupError(path, int64(len(tt.earlier)))

			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestStartupErrorReportsMissingLog(t *testing.T) {
	_, err := daemon.StartupError(filepath.Join(t.TempDir(), "daemon.log"), 0)
	require.ErrorIs(t, err, os.ErrNotExist)
}
