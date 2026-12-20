package baseline

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseValidation(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr string
	}{
		{
			name:    "unknown field",
			input:   "kennlint/deadlinetest:\n  - path: a.go\n    unknown: x\n",
			wantErr: "field unknown not found",
		},
		{
			name:    "null document",
			input:   "null\n",
			wantErr: "expected a mapping",
		},
		{
			name:    "multiple documents",
			input:   "{}\n---\n{}\n",
			wantErr: "expected one baseline document",
		},
		{
			name:    "invalid rule trailing slash",
			input:   "kennlint/:\n  - path: a.go\n",
			wantErr: "invalid rule ID",
		},
		{
			name:    "invalid rule extra slash",
			input:   "a/b/c:\n  - path: a.go\n",
			wantErr: "invalid rule ID",
		},
		{
			name:    "invalid rule whitespace",
			input:   "\"kennlint deadlinetest\":\n  - path: a.go\n",
			wantErr: "invalid rule ID",
		},
		{
			name:    "overlapping grouped and ungrouped rules",
			input:   "kennlint:\n  - path: a.go\nkennlint/deadlinetest:\n  - path: b.go\n",
			wantErr: "overlapping baseline rules",
		},
		{
			name:    "parent traversal path",
			input:   "kennlint/deadlinetest:\n  - path: ../a.go\n",
			wantErr: "repository-relative slash path",
		},
		{
			name:    "dot path",
			input:   "kennlint/deadlinetest:\n  - path: .\n",
			wantErr: "repository-relative slash path",
		},
		{
			name:    "backslash path",
			input:   "kennlint/deadlinetest:\n  - path: a\\b.go\n",
			wantErr: "repository-relative slash path",
		},
		{
			name:    "mixed selectors in same file",
			input:   "kennlint/deadlinetest:\n  - path: a.go\n    source: wait()\n  - path: a.go\n    text: msg\n",
			wantErr: "use the same selectors",
		},
		{
			name:    "non-scalar key with merge",
			input:   "<<: {}\n[a]: b\n",
			wantErr: "merge keys are not supported",
		},
		{
			name:    "duplicate mapping keys",
			input:   "kennlint/a:\n  - path: a.go\nkennlint/a:\n  - path: b.go\n",
			wantErr: "already defined",
		},
		{
			name:    "yaml alias rejected",
			input:   "a: &x\n  - path: a.go\nb: *x\n",
			wantErr: "aliases are not supported",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.input))
			require.ErrorContains(t, err, tc.wantErr)
		})
	}
}

func TestCheckPartialSelectors(t *testing.T) {
	rich := Entry{Path: "pkg/a_test.go", Text: "time.After uses a wall-clock budget", Source: "\t<-time.After(time.Minute)"}
	otherText := Entry{Path: "pkg/a_test.go", Text: "different message", Source: "\t<-time.After(time.Minute)"}
	otherSource := Entry{Path: "pkg/a_test.go", Text: "time.After uses a wall-clock budget", Source: "\t<-time.After(time.Hour)"}

	tests := []struct {
		name     string
		entry    Entry
		mismatch Entry
	}{
		{
			name:     "path only",
			entry:    Entry{Path: "pkg/a_test.go"},
			mismatch: Entry{Path: "pkg/b_test.go", Text: rich.Text, Source: rich.Source},
		},
		{
			name:     "path and text",
			entry:    Entry{Path: "pkg/a_test.go", Text: rich.Text},
			mismatch: otherText,
		},
		{
			name:     "path and source",
			entry:    Entry{Path: "pkg/a_test.go", Source: rich.Source},
			mismatch: otherSource,
		},
		{
			name:     "path text and source",
			entry:    rich,
			mismatch: otherSource,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			base := File{"kennlint/deadlinetest": {tc.entry}}
			require.NoError(t, base.Check(File{"kennlint/deadlinetest": {rich}}))

			err := base.Check(File{"kennlint/deadlinetest": {rich, rich}})
			require.ErrorContains(t, err, "new kennlint/deadlinetest")

			err = base.Check(File{"kennlint/deadlinetest": {tc.mismatch}})
			require.ErrorContains(t, err, "new kennlint/deadlinetest")
			require.ErrorContains(t, err, "stale kennlint/deadlinetest")

			err = base.Check(File{})
			require.ErrorContains(t, err, "stale kennlint/deadlinetest")
		})
	}
}

func TestCheckPrevious(t *testing.T) {
	e1 := Entry{Path: "a_test.go", Text: "msg1"}
	e2 := Entry{Path: "b_test.go", Text: "msg2"}
	prev := File{"kennlint/deadlinetest": {e1, e2}}

	// Shrinking an existing rule and adopting a new rule are both allowed.
	next := File{
		"kennlint/deadlinetest": {e1},
		"kennlint/sleeptest":    {e2},
	}
	require.NoError(t, next.CheckPrevious(prev))

	// Emptying a rule while keeping its key is allowed.
	require.NoError(t, File{"kennlint/deadlinetest": nil}.CheckPrevious(prev))

	// Deleting a previously adopted rule key is rejected.
	require.ErrorContains(t, File{}.CheckPrevious(prev), "keep the empty baseline list")

	// Rewriting selectors (e.g., re-indentation, file rename, or reworded
	// diagnostic) is allowed when the rule's entry count does not grow.
	rewritten := File{"kennlint/deadlinetest": {
		{Path: "renamed_test.go", Text: "reworded", Source: "\t\t<-time.After(time.Minute)"},
		e2,
	}}
	require.NoError(t, rewritten.CheckPrevious(prev))

	// Adding an entry to an existing rule is rejected.
	grew := File{"kennlint/deadlinetest": {e1, e2, e1}}
	require.ErrorContains(t, grew.CheckPrevious(prev), "baseline grew")
}

func TestRefresh(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	f := File{
		"kennlint/deadlinetest": {
			{Path: "a_test.go", Text: "old text", Source: "\t<-time.After(time.Minute)"},
			{Path: "b_test.go", Text: "old text", Source: "\t<-time.After(time.Hour)"},
		},
	}
	require.ErrorContains(f.Refresh("kennlint/sleeptest", nil), "has no baseline to refresh")

	// Reject growing count and keep the previous entries intact.
	require.ErrorContains(f.Refresh("kennlint/deadlinetest", []Entry{
		{Path: "a_test.go"}, {Path: "b_test.go"}, {Path: "c_test.go"},
	}), "baseline grew")
	assert.Len(f["kennlint/deadlinetest"], 2)

	// Allow refreshing selectors at equal or smaller count.
	updated := []Entry{{Path: "renamed_test.go", Text: "new text", Source: "\t\t<-time.After(time.Minute)"}}
	require.NoError(f.Refresh("kennlint/deadlinetest", updated))
	assert.Equal(updated, f["kennlint/deadlinetest"])
}

func TestExclusions(t *testing.T) {
	assert := assert.New(t)
	f := File{
		"external/style": {{Path: "web/a.css"}},
		"kennlint/deadlinetest": {
			{Path: "a+b/x_test.go", Source: "\t<-time.After(1)"},
			{Path: "a+b/x_test.go", Source: "\t<-time.After(1)"},
		},
		"errcheck": {{Path: "pkg/a.go", Text: "unchecked (err)"}},
	}
	got := f.Exclusions()
	assert.Equal([]map[string]any{
		{
			"linters": []string{"errcheck"},
			"path":    `^pkg/a\.go$`,
			"text":    `^unchecked \(err\)$`,
		},
		{
			"linters": []string{"kennlint"},
			"path":    `^a\+b/x_test\.go$`,
			"source":  "^\t<-time\\.After\\(1\\)$",
			"text":    `^deadlinetest: `,
		},
	}, got)
}

func TestFindingsValidationAndLineRange(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	_, err := Findings([]byte(`{}`), File{})
	require.ErrorContains(err, "expected an Issues array")

	_, err = Findings([]byte(`{"Issues":[{"Pos":{"Filename":"a.go"}}]}`), File{})
	require.ErrorContains(err, "missing FromLinter")

	got, err := Findings([]byte(`{"Issues":[]}`), File{"kennlint/deadlinetest": nil})
	require.NoError(err)
	assert.Empty(got)

	report := []byte(`{"Issues":[
		{"FromLinter":"kennlint","Text":"deadlinetest: msg","Pos":{"Filename":"p/a_test.go","Line":12},"SourceLines":["l10","l11","target","l13"],"LineRange":{"From":10}},
		{"FromLinter":"errcheck","Text":"unchecked","Pos":{"Filename":"p/b.go","Line":4},"SourceLines":["call()"]}
	]}`)
	got, err = Findings(report, File{"kennlint/deadlinetest": nil, "errcheck": nil})
	require.NoError(err)
	assert.Equal(File{
		"kennlint/deadlinetest": {{Path: "p/a_test.go", Text: "msg", Source: "target"}},
		"errcheck":              {{Path: "p/b.go", Text: "unchecked", Source: "call()"}},
	}, got)
}
