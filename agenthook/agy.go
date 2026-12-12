package agenthook

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
)

// agyProfile describes the Antigravity CLI (agy). Its global hooks file maps
// user-chosen hook names to event registrations:
// https://antigravity.google/docs/hooks/
func agyProfile() profileSpec {
	spec := newProfileSpec(
		Profile{
			Agent: AgentAgy, DisplayName: "Antigravity CLI",
			ConfigFilename: "hooks.json",
			// PostToolUse is left out: agy's PostToolUse payload carries no
			// tool result, which the Claude contract requires.
			SupportedEvents: []Event{
				EventSessionStart, EventUserPromptSubmit, EventPreToolUse, EventStop,
			},
		},
		formatAgyJSON,
		"run_command",
		func() (string, error) {
			dir, err := userDotDir(".gemini")
			return filepath.Join(dir, "config"), err
		},
	)
	spec.eventName = agyEventName
	// agy decision fields are required on PreToolUse and Stop, and prompt
	// control uses PreInvocation's terminationBehavior:
	// https://antigravity.google/docs/hooks/
	spec.responseFormat = responseAgy
	// SessionStart has no source, and PreInvocation's lastUserInput is the
	// prompt only when the turn came from the user.
	spec.sessionSourceRequirement = inputOptional
	spec.userPromptRequirement = inputOptional
	return spec
}

// agyEventName maps UserPromptSubmit to PreInvocation, which agy runs before
// every model call in a turn, so handlers see it more than once per prompt.
func agyEventName(event Event) string {
	if event == EventUserPromptSubmit {
		return "PreInvocation"
	}
	return string(event)
}

func checkAgy(ctx context.Context, path string, opts InstallOptions, hooks []nativeHook) CheckResult {
	result := CheckResult{Agent: AgentAgy, ConfigPath: path}
	set := func(state CheckState, reason, step string) CheckResult {
		result.State, result.Reason, result.NextStep = state, reason, step
		return result
	}
	cwd, ok := checkWorkspace(ctx, AgentAgy, opts.WorkspaceDir)
	if !ok {
		return set(CheckUnknown, fmt.Sprintf("Can't access workspace %q", opts.WorkspaceDir), "Choose a working directory for the hook check")
	}
	if !sameConfigPath(path, filepath.Join(cwd, ".agents", "hooks.json")) {
		global, err := ConfigPath(AgentAgy)
		if err != nil {
			return set(CheckUnknown, err.Error(), "Check the agent config home")
		}
		if !sameConfigPath(path, global) {
			if owner, err := newOwnership(profiles[AgentAgy], path, opts); err == nil {
				if _, err := planAgyJSONConfig(path, owner, opts.Command, hooks, false); err == nil && len(owner.foreign) > 0 {
					return set(CheckForeign, foreignReason(owner.foreign), foreignNextStep)
				}
			}
			return set(CheckUnknown, "The requested config is outside the Antigravity user and workspace hook paths", "Select the user config or .agents/hooks.json in the workspace")
		}
	}
	owner, err := newOwnership(profiles[AgentAgy], path, opts)
	if err != nil {
		return set(CheckUnknown, err.Error(), "Correct the agent hook ownership record")
	}
	plan, err := planAgyJSONConfig(path, owner, opts.Command, hooks, false)
	if err != nil {
		return set(CheckUnknown, err.Error(), "Correct the agent hook config")
	}
	result.HookCount = plan.count
	switch {
	case len(owner.foreign) > 0:
		return set(CheckForeign, foreignReason(owner.foreign), foreignNextStep)
	case plan.count == 0:
		return set(CheckMissing, "This application's hooks are not installed", "Install the application's hooks")
	case plan.invalidEnabled:
		return set(CheckUnknown, "An installed hook group has an invalid enabled setting", "Set enabled to true or false in hooks.json")
	case plan.disabled:
		return set(CheckDisabled, "An installed hook group is disabled", "Enable the hook group in Antigravity `/hooks`")
	case plan.changed:
		return set(CheckOutdated, "The installed hooks don't match this application's setup", "Reinstall the application's hooks")
	}
	executable := strings.TrimSpace(opts.Executable)
	if executable == "" {
		words, err := agyHookWords(opts.Command)
		if err != nil {
			return set(CheckUnknown, err.Error(), "Use a literal executable for the hook")
		}
		if len(words) == 0 {
			return set(CheckUnknown, "Hook command is empty", "Use a literal executable for the hook")
		}
		executable = words[0]
	}
	if err := lookupHookExecutable(cwd, executable); err != nil {
		return set(CheckUnknown, fmt.Sprintf("Can't find a usable hook command %q: %v", executable, err), "Install the executable or add its directory to PATH")
	}
	return set(CheckOK, "The configured hooks are enabled and their executable resolves. Use `/hooks` to inspect loaded hooks", "")
}
