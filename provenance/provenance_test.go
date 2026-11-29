package provenance

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	commit      = "0123456789abcdef0123456789abcdef01234567"
	buildStamp  = "2026-01-02T03:04:05Z"
	sourceStamp = "2026-01-01T03:04:05Z"
)

func fixture(t *testing.T, stamps map[string]string) string {
	t.Helper()
	name := "fixture"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(t.TempDir(), name)
	var flags []string
	for k, v := range stamps {
		flags = append(flags, "-X", "main."+k+"="+v)
	}
	cmd := exec.CommandContext(t.Context(), "go", "build", "-ldflags", strings.Join(flags, " "), "-o", path, "./testdata/fixture")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
	return path
}

func expected() Info {
	build, _ := time.Parse(time.RFC3339, buildStamp)
	source, _ := time.Parse(time.RFC3339, sourceStamp)
	return Info{SchemaVersion: SchemaVersion, Version: "1.2.3", Commit: commit, Distribution: "tap", BuildTime: build, SourceTime: source}
}

func TestInfoJSON(t *testing.T) {
	data, err := json.Marshal(Info{SchemaVersion: 42, BuildTime: expected().BuildTime.In(time.FixedZone("offset", 3600))})
	require.NoError(t, err)
	assert.JSONEq(t, `{"schema_version":42,"build_time":"2026-01-02T04:04:05+01:00"}`, string(data))
}

func TestCheckFinalBinary(t *testing.T) {
	stamps := map[string]string{"version": "1.2.3", "commit": commit, "distribution": "tap", "buildTime": "2026-01-02T04:04:05+01:00", "sourceTime": sourceStamp}
	path := fixture(t, stamps)
	want := expected()
	require.NoError(t, Check(t.Context(), path, nil, want))
	uppercase := want
	uppercase.Commit = strings.ToUpper(uppercase.Commit)
	require.NoError(t, Check(t.Context(), path, nil, uppercase))
	for _, tc := range []struct {
		name   string
		change func(*Info)
		err    string
	}{
		{
			"version with uppercase commit", func(i *Info) { i.Commit = strings.ToUpper(i.Commit); i.Version = "v1.2.3" },
			`provenance mismatch: version: got "1.2.3", want "v1.2.3"`,
		},
		{
			"commit", func(i *Info) { i.Commit = strings.Repeat("a", 40) },
			`provenance mismatch: commit: got "` + commit + `", want "` + strings.Repeat("a", 40) + `"`,
		},
		{
			"distribution", func(i *Info) { i.Distribution = "core" },
			`provenance mismatch: distribution: got "tap", want "core"`,
		},
		{
			"build time", func(i *Info) { i.BuildTime = i.BuildTime.Add(time.Second) },
			`provenance mismatch: build_time: got 2026-01-02T03:04:05Z, want 2026-01-02T03:04:06Z`,
		},
		{
			"source time", func(i *Info) { i.SourceTime = i.SourceTime.Add(time.Second) },
			`provenance mismatch: source_time: got 2026-01-01T03:04:05Z, want 2026-01-01T03:04:06Z`,
		},
		{
			"unexpected build time", func(i *Info) { i.BuildTime = time.Time{} },
			`provenance mismatch: build_time: got 2026-01-02T03:04:05Z, want absent`,
		},
		{
			"swapped times", func(i *Info) { i.BuildTime, i.SourceTime = i.SourceTime, i.BuildTime },
			`provenance mismatch: build_time: got 2026-01-02T03:04:05Z, want 2026-01-01T03:04:05Z; source_time: got 2026-01-01T03:04:05Z, want 2026-01-02T03:04:05Z`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wrong := want
			tc.change(&wrong)
			assert.EqualError(t, Check(t.Context(), path, nil, wrong), tc.err)
		})
	}
	valid := `{"schema_version":1,"version":"1.2.3","commit":"` + commit + `","distribution":"tap","build_time":"2026-01-02T04:04:05+01:00","source_time":"` + sourceStamp + `","extra":true}`
	noBuildTime := func(i *Info) { i.BuildTime = time.Time{} }
	noSourceTime := func(i *Info) { i.SourceTime = time.Time{} }
	for _, tc := range []struct {
		name, output string
		change       func(*Info)
		contains     string
	}{
		{"offset and unknown field", valid, nil, ""},
		{"source only", strings.Replace(valid, `"build_time":"2026-01-02T04:04:05+01:00",`, "", 1), noBuildTime, ""},
		{"equal times", strings.Replace(valid, sourceStamp, buildStamp, 1), func(i *Info) { i.SourceTime = i.BuildTime }, ""},
		{"zero build time", strings.Replace(valid, `2026-01-02T04:04:05+01:00`, `0001-01-01T00:00:00Z`, 1), noBuildTime, "build_time must not be zero or null"},
		{"null source time", strings.Replace(valid, `"`+sourceStamp+`"`, `null`, 1), noSourceTime, "source_time must not be zero or null"},
		{"key case differs", strings.Replace(valid, `"build_time"`, `"BUILD_TIME"`, 1), nil, "provenance mismatch: build_time: got absent, want 2026-01-02T03:04:05Z"},
		{"repeated key", strings.Replace(valid, `"extra":true`, `"version":"1.2.3"`, 1), nil, "decode provenance JSON"},
		{"malformed", "{", nil, "decode provenance JSON"},
		{"missing schema", strings.Replace(valid, `"schema_version":1,`, "", 1), nil, "unsupported observed schema_version: 0"},
		{"future schema", strings.Replace(valid, `"schema_version":1`, `"schema_version":2`, 1), nil, "unsupported observed schema_version: 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Each row's expectation matches its output except for the
			// defect under test, so only that defect can fail the check.
			rowWant := want
			if tc.change != nil {
				tc.change(&rowWant)
			}
			err := Check(t.Context(), path, []string{"output", tc.output}, rowWant)
			if tc.contains == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.contains)
			}
		})
	}
	err := Check(t.Context(), path, []string{"fail"}, want)
	require.ErrorContains(t, err, "run provenance command")
	require.ErrorContains(t, err, "fixture failed")

	// A release artifact built with only the version linker stamp.
	versionOnly := fixture(t, map[string]string{"version": "1.2.3"})
	assert.EqualError(t, Check(t.Context(), versionOnly, nil, want),
		`provenance mismatch: commit: got "", want "`+commit+`"; build_time: got absent, want 2026-01-02T03:04:05Z; source_time: got absent, want 2026-01-01T03:04:05Z; distribution: got "", want "tap"`)
}

func TestInvalidExpectations(t *testing.T) {
	for _, schema := range []int{0, 2} {
		want := expected()
		want.SchemaVersion = schema
		require.ErrorContains(t, Check(t.Context(), "nonexistent", nil, want), "invalid expectation: unsupported schema_version")
	}
	for _, change := range []func(*Info){func(i *Info) { i.Version = "" }, func(i *Info) { i.Commit = "short" }, func(i *Info) { i.Distribution = "" }, func(i *Info) { i.BuildTime = time.Time{}; i.SourceTime = time.Time{} }} {
		want := expected()
		change(&want)
		require.ErrorContains(t, Check(t.Context(), "nonexistent", nil, want), "invalid expectation")
	}
}

func TestCheckBareRelativePath(t *testing.T) {
	path := fixture(t, map[string]string{"version": "1.2.3", "commit": commit, "distribution": "tap", "buildTime": buildStamp, "sourceTime": sourceStamp})
	t.Chdir(filepath.Dir(path))
	t.Setenv("PATH", t.TempDir())
	require.NoError(t, Check(t.Context(), filepath.Base(path), nil, expected()))
}
