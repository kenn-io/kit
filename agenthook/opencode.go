package agenthook

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"go.kenn.io/kit/internal/binaryprobe"
)

//go:embed opencode_plugin.js
var openCodePlugin string

func openCodeProfile() profileSpec {
	spec := newProfileSpec(
		Profile{
			Agent: AgentOpenCode, DisplayName: "OpenCode",
			ConfigEnvironment: "OPENCODE_CONFIG_DIR",
			// The 2.x TUI loads the tui entrypoint of each <config>/plugins/<dir>/,
			// in the terminal's own process; the shared service skips a directory
			// with no server or index entry, and 1.x reads only plugins/*.js:
			// https://github.com/anomalyco/opencode/blob/v2.0.24/packages/tui/src/plugin/discovery.ts#L24-L58
			// https://github.com/anomalyco/opencode/blob/v2.0.24/packages/tui/src/plugin/context.tsx#L670
			// https://github.com/anomalyco/opencode/blob/v2.0.24/packages/plugin/src/host.ts#L43
			ConfigFilename: filepath.Join("plugins", "agenthook", "tui.js"),
			SupportedEvents: []Event{
				EventSessionStart, EventUserPromptSubmit, EventStop, EventSessionEnd,
			},
		},
		formatScript,
		"",
		openCodeDefaultDir,
	)
	spec.script = openCodePlugin
	// The plugin ignores command output, so control decisions have nowhere to go.
	spec.responseFormat = responseObservational
	// The plugin reports a root session when the terminal shows it, which has
	// no Claude source.
	spec.sessionSourceRequirement = inputOptional
	// The plugin reports a running turn from execution status, which carries no prompt.
	spec.userPromptRequirement = inputOptional
	// The plugin sends SessionEnd only when its terminal moves to another root or
	// the root is deleted, always with reason other.
	spec.sessionEndReasonRequirement = inputRequired
	return spec
}

// openCodeDefaultDir follows OpenCode's XDG rule on every OS:
// https://github.com/anomalyco/opencode/blob/v2.0.24/packages/util/src/global-roots.ts#L7
func openCodeDefaultDir() (string, error) {
	if dir := os.Getenv("XDG_CONFIG_HOME"); dir != "" {
		return filepath.Join(dir, "opencode"), nil
	}
	return userDotDir(filepath.Join(".config", "opencode"))
}

const openCodeNextStep = "Install OpenCode 2 (@opencode/cli)"

var (
	openCodeVersionTimeout = 5 * time.Second
	openCodeVersionProbe   = probeOpenCodeVersion
)

func probeOpenCodeVersion(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, openCodeVersionTimeout)
	defer cancel()
	out, err := binaryprobe.Run(ctx, "opencode", []string{"--version"})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

func parseOpenCodeVersion(output string) (version string, major int, ok bool) {
	for token := range strings.FieldsSeq(output) {
		cand := strings.TrimPrefix(token, "v")
		if !strings.Contains(cand, ".") {
			continue
		}
		v := "v" + cand
		if !semver.IsValid(v) {
			continue
		}
		n, err := strconv.Atoi(strings.TrimPrefix(semver.Major(v), "v"))
		if err != nil {
			continue
		}
		return cand, n, true
	}
	return "", 0, false
}

func isOpenCodeDevVersion(version string) bool {
	return version == "0.0.0" || strings.HasPrefix(version, "0.0.0-") || strings.HasPrefix(version, "0.0.0+")
}

func checkOpenCodeVersion(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	out, probeErr := openCodeVersionProbe(ctx)
	if probeErr != nil {
		if errors.Is(probeErr, exec.ErrNotFound) {
			return "", nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("check OpenCode version: %w", probeErr)
	}
	version, major, ok := parseOpenCodeVersion(out)
	if !ok {
		return "", fmt.Errorf("check OpenCode version: could not parse %q", strings.TrimSpace(out))
	}
	if major >= 2 || isOpenCodeDevVersion(version) {
		return "", nil
	}
	return fmt.Sprintf("OpenCode %s does not load plugins/agenthook/tui.js", version), nil
}
