package fsname

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCheckPathUnix(t *testing.T) {
	tests := []struct {
		path    string
		wantErr bool
	}{
		{path: "/home/user-a/notes.txt"},
		{path: "relative/dir/file"},
		{path: "../up/./file"},
		{path: "/srv/data/..foo"},
		{path: "", wantErr: true},
		{path: "/srv/a:b", wantErr: true},
		{path: "/srv/NUL", wantErr: true},
		{path: "/srv/conin$.log", wantErr: true},
		{path: "/srv/trailing./file", wantErr: true},
		{path: `/srv/back\slash`, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			err := checkPath(tt.path, false, pathConfig{})

			if tt.wantErr {
				assert.ErrorIs(t, err, ErrNotPortable)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestCheckPathWindows(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		cfg     pathConfig
		wantErr string
	}{
		{name: "drive path", path: `C:\Users\user-a\notes.txt`},
		{name: "forward slashes", path: `C:/Users/user-a/notes.txt`},
		{name: "relative", path: `data\file.txt`},
		{name: "stream", path: `C:\data\a:b`, wantErr: "portable form"},
		{name: "device element", path: `C:\data\CON.txt`, wantErr: "portable form"},
		{name: "trailing dot", path: `C:\data.\x`, wantErr: "portable form"},
		{name: "drive relative", path: `C:data\x`, wantErr: "current directory of drive"},
		{name: "rooted without drive", path: `\data\x`, wantErr: "rooted without a drive"},
		{name: "unc refused", path: `\\server\share\x`, wantErr: "network share"},
		{name: "unc allowed", path: `\\server\share\x`, cfg: pathConfig{allowUNC: true}},
		{name: "unc allowed checks elements", path: `\\server\share\a:b`, cfg: pathConfig{allowUNC: true}, wantErr: "portable form"},
		{name: "long path refused", path: `\\?\C:\data\x`, wantErr: "long-path form"},
		{name: "long path allowed", path: `\\?\C:\data\x`, cfg: pathConfig{allowLongPath: true}},
		{name: "long unc needs unc", path: `\\?\UNC\server\share\x`, cfg: pathConfig{allowLongPath: true}, wantErr: "network share"},
		{name: "long unc allowed", path: `\\?\UNC\server\share\x`, cfg: pathConfig{allowLongPath: true, allowUNC: true}},
		{name: "long path volume guid", path: `\\?\Volume{0}\x`, cfg: pathConfig{allowLongPath: true}, wantErr: "not a drive path"},
		{name: "device namespace", path: `\\.\PhysicalDrive0`, cfg: pathConfig{allowLongPath: true, allowUNC: true}, wantErr: "device namespace"},
		{name: "nt namespace", path: `\??\C:\x`, cfg: pathConfig{allowLongPath: true}, wantErr: "device namespace"},
		{name: "short name", path: `C:\PROGRA~1\app`, wantErr: "8.3 short name"},
		{name: "short name with extension", path: `C:\data\REPORT~1.TXT`, wantErr: "8.3 short name"},
		{name: "short name with tilde in prefix", path: `C:\data\A~BLON~1.TXT`, wantErr: "8.3 short name"},
		{name: "short name with leading tilde", path: `C:\data\~1~2.TXT`, wantErr: "8.3 short name"},
		{name: "long name with tilde in prefix past eight characters", path: `C:\data\A~BLONG~1.TXT`},
		{name: "long name with tilde past eight characters", path: `C:\data\REPORT~12.TXT`},
		{name: "non-ASCII short name", path: `C:\data\RÉSUMÉ~1.TXT`, wantErr: "8.3 short name"},
		{name: "long path with slash", path: `\\?\C:/data/x`, cfg: pathConfig{allowLongPath: true}, wantErr: "uses / after"},
		{name: "long path with dot dot", path: `\\?\C:\data\..\x`, cfg: pathConfig{allowLongPath: true}, wantErr: `".." after`},
		{name: "long unc lower case", path: `\\?\unc\server\share\x`, cfg: pathConfig{allowLongPath: true, allowUNC: true}},
		{name: "short name allowed", path: `C:\PROGRA~1\app`, cfg: pathConfig{allowShortName: true}},
		{name: "long tilde name", path: `C:\data\backup~2024-01.tar`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkPath(tt.path, true, tt.cfg)

			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrNotPortable)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCheckRelPath(t *testing.T) {
	tests := []struct {
		name    string
		rel     string
		wantErr bool
	}{
		{name: "single element", rel: "notes.txt"},
		{name: "nested", rel: "sessions/2026/rollout-01.jsonl"},
		{name: "inner space", rel: "my notes/file .x.txt"},
		{name: "dot dot prefix is a name", rel: "a/..foo"},
		{name: "device prefix is a name", rel: "console/com10.txt"},
		{name: "empty", rel: "", wantErr: true},
		{name: "dot", rel: ".", wantErr: true},
		{name: "dot dot", rel: "..", wantErr: true},
		{name: "absolute", rel: "/a/b", wantErr: true},
		{name: "trailing slash", rel: "a/b/", wantErr: true},
		{name: "doubled slash", rel: "a//b", wantErr: true},
		{name: "dot element", rel: "./a", wantErr: true},
		{name: "parent escape", rel: "../a", wantErr: true},
		{name: "inner parent", rel: "a/../b", wantErr: true},
		{name: "backslash", rel: `a\b`, wantErr: true},
		{name: "drive letter", rel: "C:/a", wantErr: true},
		{name: "stream", rel: "a/b:c", wantErr: true},
		{name: "wildcard", rel: "a/b*c", wantErr: true},
		{name: "device in directory", rel: "nul/a", wantErr: true},
		{name: "device with spaces before extension", rel: "a/CON  .log", wantErr: true},
		{name: "trailing dot element", rel: "a./b", wantErr: true},
		{name: "leading space element", rel: "a/ b", wantErr: true},
		{name: "control character", rel: "a/b\x01", wantErr: true},
		{name: "invalid utf8", rel: "a/\xff", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckRelPath(tt.rel)

			if tt.wantErr {
				assert.ErrorIs(t, err, ErrNotPortable)
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestUnquoteWindowsPath(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		windows bool
		want    string
	}{
		{name: "copy as path", path: `"C:\work\repo"`, windows: true, want: `C:\work\repo`},
		{name: "one pair only", path: `""C:\work""`, windows: true, want: `"C:\work"`},
		{name: "unquoted", path: `C:\work\repo`, windows: true, want: `C:\work\repo`},
		{name: "unpaired", path: `"C:\work`, windows: true, want: `"C:\work`},
		{name: "lone quote", path: `"`, windows: true, want: `"`},
		{name: "single quotes", path: `'C:\work'`, windows: true, want: `'C:\work'`},
		{name: "unix keeps quotes", path: `"/srv/data"`, want: `"/srv/data"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, unquotePath(tt.path, tt.windows))
		})
	}
}
