package provenance

import (
	"context"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/kit/internal/binaryprobe"
)

// SchemaVersion is the supported version of the JSON provenance record.
const SchemaVersion = 1

// Info is the machine-readable provenance reported by a binary.
type Info struct {
	SchemaVersion int       `json:"schema_version,omitzero"`
	Version       string    `json:"version,omitzero"`
	Commit        string    `json:"commit,omitzero"`
	BuildTime     time.Time `json:"build_time,omitzero"`
	SourceTime    time.Time `json:"source_time,omitzero"`
	Distribution  string    `json:"distribution,omitzero"`
}

// Check runs the executable at path with args and compares the JSON record it
// prints on stdout with want. Path names a file, not a command: a bare name
// such as "tool" runs ./tool and is never looked up in PATH. The run may take
// at most a minute and print at most 16 KiB on stdout.
//
// Commit hashes compare case-insensitively and timestamps as instants; the
// other fields must match exactly. A mismatch error names every field that
// differs.
func Check(ctx context.Context, path string, args []string, want Info) error {
	_, hexErr := hex.DecodeString(want.Commit)
	switch {
	case want.SchemaVersion != SchemaVersion:
		return fmt.Errorf("invalid expectation: unsupported schema_version: %d (want %d)", want.SchemaVersion, SchemaVersion)
	case want.Version == "":
		return errors.New("invalid expectation: version is required")
	case (len(want.Commit) != 40 && len(want.Commit) != 64) || hexErr != nil:
		return errors.New("invalid expectation: commit must be a full hex hash")
	case want.Distribution == "":
		return errors.New("invalid expectation: distribution is required")
	case want.BuildTime.IsZero() && want.SourceTime.IsZero():
		return errors.New("invalid expectation: build_time or source_time is required")
	}
	if !filepath.IsAbs(path) && filepath.Dir(path) == "." {
		path = "." + string(os.PathSeparator) + path
	}
	out, err := binaryprobe.Run(ctx, path, args)
	if err != nil {
		return fmt.Errorf("run provenance command: %w", err)
	}
	got, err := decode(out)
	if err != nil {
		prefix := out[:min(len(out), 200)]
		return fmt.Errorf("decode provenance JSON: %w; got: %q", err, prefix)
	}
	if got.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported observed schema_version: %d (want %d)", got.SchemaVersion, SchemaVersion)
	}
	var diffs []string
	for _, f := range []struct {
		name      string
		equal     bool
		got, want string
	}{
		{"version", got.Version == want.Version, strconv.Quote(got.Version), strconv.Quote(want.Version)},
		{"commit", strings.EqualFold(got.Commit, want.Commit), strconv.Quote(got.Commit), strconv.Quote(want.Commit)},
		{"build_time", got.BuildTime.Equal(want.BuildTime), stamp(got.BuildTime), stamp(want.BuildTime)},
		{"source_time", got.SourceTime.Equal(want.SourceTime), stamp(got.SourceTime), stamp(want.SourceTime)},
		{"distribution", got.Distribution == want.Distribution, strconv.Quote(got.Distribution), strconv.Quote(want.Distribution)},
	} {
		if !f.equal {
			diffs = append(diffs, fmt.Sprintf("%s: got %s, want %s", f.name, f.got, f.want))
		}
	}
	if len(diffs) > 0 {
		return fmt.Errorf("provenance mismatch: %s", strings.Join(diffs, "; "))
	}
	return nil
}

func stamp(t time.Time) string {
	if t.IsZero() {
		return "absent"
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// decode parses a provenance record with encoding/json/v2, so key names are
// case-sensitive and a repeated key is an error. A timestamp that is present
// must be a non-zero RFC 3339 time; omitted timestamps stay zero.
func decode(out []byte) (Info, error) {
	var rec struct {
		Info
		BuildTime  jsontext.Value `json:"build_time"`
		SourceTime jsontext.Value `json:"source_time"`
	}
	if err := json.Unmarshal(out, &rec); err != nil {
		return Info{}, err
	}
	for _, f := range []struct {
		name string
		raw  jsontext.Value
		dst  *time.Time
	}{
		{"build_time", rec.BuildTime, &rec.Info.BuildTime},
		{"source_time", rec.SourceTime, &rec.Info.SourceTime},
	} {
		if f.raw == nil {
			continue
		}
		if err := json.Unmarshal(f.raw, f.dst); err != nil {
			return Info{}, err
		}
		if f.dst.IsZero() {
			return Info{}, fmt.Errorf("%s must not be zero or null", f.name)
		}
	}
	return rec.Info, nil
}
