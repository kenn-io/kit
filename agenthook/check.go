package agenthook

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/kit/internal/codexapp"
	"go.kenn.io/kit/pathresolve"
)

// CheckState describes what prevents an agent from using an application's hooks.
type CheckState string

const (
	CheckOK        CheckState = "ok"
	CheckMissing   CheckState = "missing"
	CheckOutdated  CheckState = "outdated"
	CheckUntrusted CheckState = "untrusted"
	CheckModified  CheckState = "modified"
	CheckDisabled  CheckState = "disabled"
	CheckForeign   CheckState = "foreign"
	CheckUnknown   CheckState = "unknown"
)

// CheckResult reports observed hooks, a reason, and a corrective step.
type CheckResult struct {
	Agent      Agent
	ConfigPath string
	State      CheckState
	HookCount  int
	Reason     string
	NextStep   string
}

// checkWorkspace returns the workspace's absolute path, or false when it isn't a directory. For
// Codex it also reports the workspace, with no hooks, through the internal hook
// callback, so setup can snapshot it before install even when no hooks are installed.
func checkWorkspace(ctx context.Context, agent Agent, dir string) (string, bool) {
	cwd, err := filepath.Abs(dir)
	info, statErr := os.Stat(cwd)
	if err != nil || statErr != nil || !info.IsDir() {
		return "", false
	}
	if agent == AgentCodex {
		codexapp.ReportHooks(ctx, cwd, nil)
	}
	return cwd, true
}

// Check inspects registrations without running hooks or changing hook config or trust.
// Starting Codex app-server may create state files and install bundled skills,
// and checking OpenCode runs `opencode --version` when opencode is on PATH.
// A transient failure can cause Check to start Codex a second time.
// Invalid install options return an error. Inspection failures return unknown.
func Check(ctx context.Context, agent Agent, opts InstallOptions) (CheckResult, error) {
	// Check always diagnoses current ownership rather than simulating takeover.
	opts.ReplaceForeign = false
	spec, path, hooks, opts, argv, err := prepareRegistration(agent, opts, false)
	if err != nil {
		return CheckResult{}, err
	}
	if agent == AgentAgy {
		return checkAgy(ctx, path, opts, hooks), nil
	}
	result := CheckResult{Agent: agent, ConfigPath: path}
	set := func(state CheckState, reason, step string) (CheckResult, error) {
		result.State, result.Reason, result.NextStep = state, reason, step
		return result, nil
	}
	if agent != AgentClaude && agent != AgentCodex {
		// Install refuses foreign hooks for every agent, so report them here too.
		if reason, ok := checkForeign(spec, path, opts, argv, hooks); ok {
			return set(CheckForeign, reason, foreignNextStep)
		}
		if agent == AgentOpenCode {
			reason, err := checkOpenCodeVersion(ctx)
			if err != nil {
				return set(CheckUnknown, err.Error(), "Check the opencode executable on PATH")
			}
			if reason != "" {
				return set(CheckUnknown, reason, openCodeNextStep)
			}
		}
		return set(CheckUnknown, "Hook inspection is unavailable for this agent", "Inspect hooks in the agent")
	}
	active, err := ConfigPath(agent)
	if err != nil {
		return set(CheckUnknown, err.Error(), "Check the agent config home")
	}
	if !sameConfigPath(path, active) {
		if reason, ok := checkForeign(spec, path, opts, argv, hooks); ok {
			return set(CheckForeign, reason, foreignNextStep)
		}
		return set(CheckUnknown, "The requested config is outside the active user config", "Set the agent config home to the requested config directory")
	}
	root, _, err := readJSONConfig(path)
	if err != nil {
		return set(CheckUnknown, err.Error(), "Correct the agent hook config")
	}
	owner, err := newOwnership(spec, path, opts)
	if err != nil {
		return set(CheckUnknown, err.Error(), "Correct the agent hook ownership record")
	}
	cwd, ok := checkWorkspace(ctx, agent, opts.WorkspaceDir)
	if !ok {
		return set(CheckUnknown, fmt.Sprintf("Can't access workspace %q", opts.WorkspaceDir), "Choose a working directory for the hook check")
	}
	// Planning finds the adoptable and foreign entries; it writes nothing.
	_, changed, err := planConfig(spec, path, owner, opts.Command, opts.CommandWindows, argv, hooks, false, cwd, opts.ReplaceMoved)
	if err != nil {
		return set(CheckUnknown, err.Error(), "Correct the agent hook config")
	}
	records, err := ownedRegistrations(root, path, owner)
	if err != nil {
		return set(CheckUnknown, err.Error(), "Correct the agent hook config")
	}
	result.HookCount = len(records)
	if len(owner.foreign) > 0 {
		return set(CheckForeign, foreignReason(owner.foreign), foreignNextStep)
	}
	if len(records) == 0 {
		return set(CheckMissing, "This application's hooks are not installed", "Install the application's hooks")
	}
	if agent == AgentClaude {
		disabled, err := claudeHooksDisabled(ctx, root, cwd)
		if err != nil {
			return set(CheckUnknown, err.Error(), "Check Claude Code user, project, and local settings")
		}
		if disabled {
			return set(CheckDisabled, "Claude Code settings turn off all hooks", "Set disableAllHooks to false in the Claude Code settings that apply here")
		}
	}
	state, reason, step := CheckOK, "", ""
	if agent == AgentCodex {
		state, reason, step = checkCodex(ctx, path, cwd, records)
		if state != CheckOK && state != CheckUntrusted {
			return set(state, reason, step)
		}
	}
	if changed {
		return set(CheckOutdated, "The installed hooks don't match this application's setup", "Reinstall the application's hooks")
	}
	if state == CheckUntrusted {
		return set(state, reason, step)
	}
	for _, record := range records {
		words, err := hookWords(record.handler)
		if err != nil {
			return set(CheckUnknown, err.Error(), "Use a literal executable for the hook")
		}
		if err := lookupHookExecutable(cwd, words[0]); err != nil {
			return set(CheckUnknown, fmt.Sprintf("Can't find a usable hook command %q: %v", words[0], err), "Install the executable or add its directory to PATH")
		}
	}
	if agent == AgentClaude {
		return set(CheckOK, "Claude Code's user, project, and local settings allow these hooks, and this process can find their command. Organization policy and whether Claude Code loads them have not been checked", "")
	}
	return set(CheckOK, "Codex reports these hooks enabled and trusted, and this process can find their command", "")
}

func sameConfigPath(a, b string) bool {
	infoA, statA := os.Stat(a)
	infoB, statB := os.Stat(b)
	if statA == nil && statB == nil {
		return os.SameFile(infoA, infoB)
	}
	a, errA := pathresolve.EvalSymlinksAllowMissing(a)
	b, errB := pathresolve.EvalSymlinksAllowMissing(b)
	return errA == nil && errB == nil && a == b
}

type ownedRegistration struct {
	event               string
	group, handlerIndex int
	handler             map[string]any
}

func ownedRegistrations(root map[string]any, path string, owner *ownership) ([]ownedRegistration, error) {
	hooks, err := jsonHooksObject(root, path, false)
	if err != nil {
		return nil, err
	}
	var records []ownedRegistration
	for event := range hooks {
		entries, err := jsonEventEntries(hooks, event, path)
		if err != nil {
			return nil, err
		}
		for i, raw := range entries {
			group, ok := raw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("invalid hook group for %s", event)
			}
			handlers, ok := group["hooks"].([]any)
			if !ok {
				return nil, fmt.Errorf("invalid hook handlers for %s", event)
			}
			for j, raw := range handlers {
				handler, ok := raw.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("invalid hook handler for %s", event)
				}
				matcher, _ := group["matcher"].(string)
				if owner.claims(event, matcher, nestedText(handler), handler, group) {
					records = append(records, ownedRegistration{event, i, j, handler})
				}
			}
		}
	}
	return records, nil
}

const foreignNextStep = "Remove them, or reinstall with --replace to take them over"

func checkForeign(spec profileSpec, path string, opts InstallOptions, argv []string, hooks []nativeHook) (string, bool) {
	owner, err := newOwnership(spec, path, opts)
	if err != nil {
		return "", false
	}
	if _, _, err := planConfig(spec, path, owner, opts.Command, opts.CommandWindows, argv, hooks, false, opts.WorkspaceDir, opts.ReplaceMoved); err == nil && len(owner.foreign) > 0 {
		return foreignReason(owner.foreign), true
	}
	return "", false
}

// foreignReason names the marker hooks the application did not write.
func foreignReason(foreign []ForeignHook) string {
	hooks := make([]string, len(foreign))
	for i, hook := range foreign {
		hooks[i] = hook.String()
	}
	return fmt.Sprintf("%d hook(s) containing this application's marker are not recorded as written by it: %s",
		len(foreign), strings.Join(hooks, ", "))
}
