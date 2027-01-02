package agenthook

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	"go.kenn.io/kit/consolewindow"
	gitcmd "go.kenn.io/kit/git/cmd"
	gitrepo "go.kenn.io/kit/git/repo"
)

func claudeProfile() profileSpec {
	return claudeProfileForOS(runtime.GOOS)
}

func claudeProfileForOS(goos string) profileSpec {
	shellTool := ToolBash
	if goos == "windows" {
		// On Windows, Claude Code runs shell commands through its PowerShell
		// tool when Git Bash is unavailable and by default for claude.ai and
		// Console accounts:
		// https://code.claude.com/docs/en/hooks#matcher-patterns
		shellTool = "Bash|PowerShell"
	}
	spec := newProfileSpec(
		Profile{
			Agent: AgentClaude, DisplayName: "Claude Code",
			ConfigEnvironment: "CLAUDE_CONFIG_DIR", ConfigFilename: "settings.json",
			SupportedEvents: []Event{
				EventSessionStart, EventUserPromptSubmit, EventPreToolUse,
				EventPostToolUse, EventPostToolUseFailure, EventPermissionRequest,
				EventNotification, EventInterrupt, EventStop, EventSessionEnd,
			},
		},
		formatNestedJSON,
		shellTool,
		func() (string, error) { return userDotDir(".claude") },
	)
	if goos == "windows" {
		spec.formerShellTool = ToolBash
	}
	spec.shellToolNames = []string{ToolBash, "PowerShell"}
	// Claude defines the package's public response vocabulary:
	// https://code.claude.com/docs/en/hooks#json-output
	spec.responseFormat = responseClaude
	// Claude SessionStart and SessionEnd require source and reason:
	// https://code.claude.com/docs/en/hooks#hook-inputs
	spec.sessionSourceRequirement = inputRequired
	spec.sessionEndReasonRequirement = inputRequired
	// Windows Claude runs a command string through Git Bash, which strips
	// backslashes, or PowerShell; the exec form ("command" plus "args") runs the
	// executable directly: https://code.claude.com/docs/en/hooks#command-hook-fields
	spec.windowsCommandStyle = windowsCommandExec
	return spec
}

// https://code.claude.com/docs/en/settings#settings-precedence
func claudeHooksDisabled(ctx context.Context, user map[string]any, cwd string) (bool, error) {
	paths := []string{filepath.Join(cwd, ".claude", "settings.json"), filepath.Join(cwd, ".claude", "settings.local.json")}
	if runtime.GOOS != "windows" {
		// Claude keeps local settings at the main checkout root on Unix.
		// https://code.claude.com/docs/en/settings#where-claude-code-keeps-the-local-file-in-a-git-repository
		root, err := claudeMainRoot(ctx, cwd, isAppleGit(), "/usr/bin/xcode-select")
		if err != nil && !gitcmd.IsExitCode(err, 128) && !errors.Is(err, exec.ErrNotFound) {
			return false, err
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return false, err
		}
		if root != "" && !sameConfigPath(root, cwd) && !sameConfigPath(root, home) && claudeRootSettingsOwned(root) {
			paths = append(paths, filepath.Join(root, ".claude", "settings.local.json"))
		}
	}
	layers := []map[string]any{user}
	for _, path := range paths {
		settings, _, err := readJSONConfig(path)
		if err != nil {
			return false, err
		}
		layers = append(layers, settings)
	}
	disabled := false
	for _, settings := range layers {
		if value, exists := settings["disableAllHooks"]; exists {
			var ok bool
			disabled, ok = value.(bool)
			if !ok {
				return false, errors.New("Claude Code setting disableAllHooks must be a boolean")
			}
		}
	}
	return disabled, nil
}

func isAppleGit() bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	path, err := exec.LookPath("git")
	return err == nil && sameConfigPath(path, "/usr/bin/git")
}

func claudeMainRoot(ctx context.Context, cwd string, appleGit bool, xcodeSelect string) (string, error) {
	if appleGit {
		err := consolewindow.CommandContext(ctx, xcodeSelect, "--print-path").Run()
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			return "", exec.ErrNotFound
		}
		if err != nil {
			return "", err
		}
	}
	return gitrepo.MainRoot(ctx, cwd)
}
