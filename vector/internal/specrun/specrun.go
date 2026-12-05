// Package specrun runs the everystate TLA+ model checker from tests, and
// records runs of real code for everystate conform.
//
// mise.toml pins everystate. Without it on PATH, model checks are skipped
// and conformance checks are left out, unless KIT_REQUIRE_EVERYSTATE is
// set, which CI does so a missing checker fails instead of passing.
package specrun

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/kit/consolewindow"
)

const requireEnv = "KIT_REQUIRE_EVERYSTATE"

// Lookup returns the everystate binary. ok is false when it is not on PATH;
// tb then fails if KIT_REQUIRE_EVERYSTATE is set.
func Lookup(tb testing.TB) (path string, ok bool) {
	tb.Helper()
	path, err := exec.LookPath("everystate")
	if err == nil {
		return path, true
	}
	if os.Getenv(requireEnv) != "" {
		require.FailNowf(tb, "everystate is required but not on PATH", "run mise install: %v", err)
	}
	return "", false
}

// Run runs everystate with args from dir and returns its exit status and
// combined output. Without everystate it skips tb.
func Run(tb testing.TB, dir string, args ...string) (int, string) {
	tb.Helper()
	path, ok := Lookup(tb)
	if !ok {
		tb.Skip("everystate is not on PATH; run mise install to check the TLA+ specs")
	}
	return run(tb, path, dir, args...)
}

func run(tb testing.TB, path, dir string, args ...string) (int, string) {
	tb.Helper()
	cmd := consolewindow.CommandContext(tb.Context(), path, args...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return exit.ExitCode(), out.String()
	}
	require.NoError(tb, err, "run everystate")
	return 0, out.String()
}

// Trace records a run of real code as everystate conform observations: one
// per spec action, with the spec variables the code can see after it.
type Trace struct {
	lines []map[string]any
}

// Observe records a step. An empty action records the initial state. It
// returns the observation's index for Amend.
func (t *Trace) Observe(action string, state map[string]any) int {
	line := map[string]any{"state": state}
	if action != "" {
		line["action"] = action
	}
	t.lines = append(t.lines, line)
	return len(t.lines) - 1
}

// Amend sets a variable on an earlier observation, for a value the code
// learns only later, such as what a call finally returned.
func (t *Trace) Amend(i int, name string, value any) {
	t.lines[i]["state"].(map[string]any)[name] = value
}

// Conform checks the trace against spec in dir with config, allowing up to
// hidden unlogged spec steps before each observation. Without everystate
// it does nothing, unless KIT_REQUIRE_EVERYSTATE is set.
func (t *Trace) Conform(tb testing.TB, dir, spec, config string, hidden int) {
	tb.Helper()
	path, ok := Lookup(tb)
	if !ok {
		return
	}
	var b bytes.Buffer
	for _, line := range t.lines {
		data, err := json.Marshal(line)
		require.NoError(tb, err)
		b.Write(data)
		b.WriteByte('\n')
	}
	file := filepath.Join(tb.TempDir(), "trace.jsonl")
	require.NoError(tb, os.WriteFile(file, b.Bytes(), 0o600))
	code, out := run(tb, path, dir, "conform", "-hidden", strconv.Itoa(hidden), "-config", config, "-trace", file, spec)
	assert.Equal(tb, 0, code, "the run does not conform to %s:\n%s\n%s", spec, b.String(), out)
}
