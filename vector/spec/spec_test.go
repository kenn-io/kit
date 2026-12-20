// Package spec_test model-checks the TLA+ models of the vector stores'
// concurrency protocols in this directory with everystate.
package spec_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/vector/internal/specrun"
)

// TestModels checks every reachable state of each model. Each model has a
// configuration of the shipped protocol, which must pass, and mutations,
// which must fail on the named invariant: a check that cannot fail proves
// nothing.
func TestModels(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		spec, config string
		violated     string
	}{
		{"MetricColumn.tla", "MetricColumn.cfg", ""},
		// Without the second column check, a lookup reads a new L2
		// generation as cosine.
		{"MetricColumn.tla", "MetricColumnNoRecheck.cfg", "NoMisread"},
		// The second check relies on the column never being dropped.
		{"MetricColumn.tla", "MetricColumnDrop.cfg", "NoMisread"},
		// It also relies on writers adding the column before they create
		// a non-cosine generation.
		{"MetricColumn.tla", "MetricColumnEarlyWrite.cfg", "NoMisread"},
		{"ScanValidate.tla", "ScanValidate.cfg", ""},
		// Without the final join, a scanned document deleted before the
		// read ends is still returned.
		{"ScanValidate.tla", "ScanValidateNoJoin.cfg", "NoStaleHit"},
		// The join checks that a rowid is live, so it relies on a rowid
		// never coming back with another vector.
		{"ScanValidate.tla", "ScanValidateReuse.cfg", "NoStaleHit"},
	} {
		t.Run(strings.TrimSuffix(tc.config, ".cfg"), func(t *testing.T) {
			t.Parallel()
			code, out := specrun.Run(t, ".", "-json", "-workers", "auto", "-config", tc.config, tc.spec)
			lines := strings.Split(strings.TrimSpace(out), "\n")
			var result struct {
				Status string `json:"status"`
				Name   string `json:"name"`
			}
			require.NoError(t, json.Unmarshal([]byte(lines[len(lines)-1]), &result), out)
			if tc.violated == "" {
				assert.Equal(t, 0, code, out)
				assert.Equal(t, "ok", result.Status, out)
				return
			}
			assert.Equal(t, 12, code, out)
			assert.Equal(t, "invariant", result.Status, out)
			assert.Equal(t, tc.violated, result.Name, out)
		})
	}
}
