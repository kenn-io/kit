package agenthook

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"

	"go.kenn.io/kit/internal/codexapp"
)

func codexProfile() profileSpec {
	spec := newProfileSpec(
		Profile{
			Agent: AgentCodex, DisplayName: "Codex",
			ConfigEnvironment: "CODEX_HOME", ConfigFilename: "hooks.json",
			SupportedEvents: []Event{
				EventSessionStart, EventUserPromptSubmit, EventPreToolUse,
				EventPostToolUse, EventPermissionRequest, EventInterrupt, EventStop, EventSessionEnd,
			},
		},
		formatNestedJSON,
		"^Bash$",
		func() (string, error) { return userDotDir(".codex") },
	)
	spec.windowsCommandStyle = windowsCommandNested
	spec.shellToolName = ToolBash
	// Codex hooks use the Claude-compatible JSON response and lifecycle input
	// contract, including SessionStart source and SessionEnd reason:
	// https://developers.openai.com/codex/config-advanced#hooks
	spec.responseFormat = responseClaude
	spec.sessionSourceRequirement = inputRequired
	spec.sessionEndReasonRequirement = inputRequired
	return spec
}

var (
	codexCheckTimeout = 28 * time.Second
	codexAttemptLimit = codexapp.ColdStartLimit
)

// checkCodex reads native discovery and consent state. It never writes trust.
func checkCodex(ctx context.Context, path, cwd string, owned []ownedRegistration) (CheckState, string, string) {
	ctx, cancel := context.WithTimeout(ctx, codexCheckTimeout)
	defer cancel()
	const retryPause = 500 * time.Millisecond
	var state CheckState
	var reason, step string
	_, retryErr := backoff.Retry(ctx, func() (struct{}, error) {
		var err error
		state, reason, step, err = checkCodexAttempt(ctx, path, cwd, owned)
		if err == nil {
			return struct{}{}, nil
		}
		if !transientCodexError(err) {
			return struct{}{}, backoff.Permanent(err)
		}
		return struct{}{}, err
	}, backoff.WithBackOff(backoff.NewConstantBackOff(retryPause)), backoff.WithMaxTries(2), backoff.WithMaxElapsedTime(0))
	if retryErr != nil {
		cause := backoff.AsRetryError(retryErr).Cause
		if !errors.Is(cause, backoff.ErrPermanent) && !errors.Is(cause, backoff.ErrExhausted) && ctx.Err() != nil {
			state, reason, step = codexFailure(ctx.Err(), step)
		}
	}
	return state, reason, step
}

func transientCodexError(err error) bool {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) || transientCodexResourceError(err) {
		return true
	}
	pathErr, ok := errors.AsType[*os.PathError](err)
	return ok && !errors.Is(err, os.ErrPermission) && (pathErr.Op == "read" || pathErr.Op == "write")
}

func checkCodexAttempt(ctx context.Context, path, cwd string, owned []ownedRegistration) (CheckState, string, string, error) {
	client, err := codexapp.Start(ctx, codexapp.Executable(ctx), cwd, codexAttemptLimit)
	if err != nil {
		state, reason, step := codexFailure(err, "Check Codex app-server startup and retry")
		return state, reason, step, err
	}
	defer client.Close()
	var config struct {
		Config *struct {
			Features struct {
				Hooks *bool `json:"hooks"`
			} `json:"features"`
		} `json:"config"`
	}
	if err := client.Call("config/read", map[string]any{"includeLayers": false, "cwd": cwd}, &config); err != nil {
		state, reason, step := codexFailure(err, "Check Codex config and retry")
		return state, reason, step, err
	}
	if config.Config == nil {
		return CheckUnknown, "Codex didn't report whether hooks are enabled for this workspace", "Check Codex config and retry", nil
	}
	if enabled := config.Config.Features.Hooks; enabled != nil && !*enabled {
		return CheckDisabled, "Codex hooks are turned off for this workspace", "Set features.hooks to true in the Codex config that applies to this workspace", nil
	}
	hooks, loadErrors, err := codexapp.ListHooks(client, cwd)
	if errors.Is(err, codexapp.ErrHooksUnreported) {
		return CheckUnknown, "Codex didn't report hooks for this folder", "Check hooks in Codex and retry", nil
	}
	if err != nil {
		state, reason, step := codexFailure(err, "Check hooks in Codex and retry")
		return state, reason, step, err
	}
	if len(loadErrors) > 0 {
		return CheckUnknown, fmt.Sprintf("Codex reported errors while loading hooks: %s", loadErrors), "Fix the reported hook errors", nil
	}
	var matched []codexapp.Hook
	states := make(map[string]bool)
	missing := make(map[int]bool)
	// Codex before 0.150 omits Interrupt from hook discovery.
	for i, registration := range owned {
		if registration.event != string(EventInterrupt) {
			missing[i] = true
		}
	}
	for _, hook := range hooks {
		if hook.Source != "user" || !sameConfigPath(hook.SourcePath, path) {
			continue
		}
		suffix, ok := strings.CutPrefix(hook.Key, hook.SourcePath+":")
		if !ok {
			continue
		}
		for i, registration := range owned {
			key := fmt.Sprintf("%s:%d:%d", strings.ToLower(registration.event), registration.group, registration.handlerIndex)
			if strings.ReplaceAll(suffix, "_", "") != key {
				continue
			}
			delete(missing, i)
			command, _ := registration.handler["command"].(string)
			windows, _ := registration.handler["commandWindows"].(string)
			if hook.Command != "" && (hook.Command == command || hook.Command == windows) {
				matched = append(matched, hook)
			}
			if !hook.Enabled {
				states["disabled"] = true
			}
			switch hook.TrustStatus {
			case "trusted", "managed", "untrusted", "modified":
				states[hook.TrustStatus] = true
			default:
				return CheckUnknown, "Codex reported unknown hook trust state: " + hook.TrustStatus, "Review hooks in Codex with /hooks", nil
			}
		}
	}
	codexapp.ReportHooks(ctx, cwd, matched)
	if len(missing) != 0 {
		return CheckUnknown, "Codex didn't list all of this application's installed hooks", "Open Codex and run /hooks to review the hooks", nil
	}
	for _, state := range []CheckState{CheckDisabled, CheckModified, CheckUntrusted} {
		if states[string(state)] {
			return state, "Codex says these hooks need review: " + string(state), "Open Codex and run /hooks to review the hooks", nil
		}
	}
	return CheckOK, "", "", nil
}

func codexFailure(err error, step string) (CheckState, string, string) {
	if errors.Is(err, exec.ErrNotFound) {
		step = "Check the Codex executable path or PATH"
	}
	return CheckUnknown, err.Error(), step
}
