package agenthook

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/kit/internal/configfile"
	"go.kenn.io/kit/pathresolve"
)

// Hook describes one command registration using Claude Code event and matcher
// names. An empty matcher observes every invocation
// of the event. A zero timeout omits the timeout field. Script profiles default
// to 60 seconds per command;
// omp also applies its callback and decision-command limits. Other harnesses
// use their own defaults. omp accepts only the Bash matcher on its three tool
// events; Pi and OpenCode accept none.
type Hook struct {
	Event   Event
	Matcher string
	Timeout time.Duration
	// StatusMessage names new or updated Codex handlers. Keep existing labels on reinstall.
	StatusMessage string
}

// InstallOptions describes an application's hooks. Set Executable and Arguments
// to have kit construct commands for every supported shell. Command,
// CommandWindows, and CommandPowerShell are raw overrides for the native,
// Win32 argv, and PowerShell forms respectively; do not combine them with
// Executable. Marker must be a stable, application-namespaced substring unique
// to commands the caller owns; it identifies those commands across binary path
// changes. On Windows, Claude Code hooks built from Executable are written in
// exec form, which needs an executable such as an .exe rather than a .cmd or
// .bat shim, and the marker matches the executable and arguments joined by
// spaces. Pi hooks always use exec form on every OS: they require Executable,
// reject raw commands and matchers, and match the marker the same way. Hooks
// defaults to every event supported by the selected profile.
type InstallOptions struct {
	// WorkspaceDir selects the workspace Check inspects and where setup and
	// Check resolve relative executables. Empty means the process directory.
	WorkspaceDir      string
	ConfigPath        string
	Executable        string
	Arguments         []string
	Command           string
	CommandWindows    string
	CommandPowerShell string
	Marker            string
	Hooks             []Hook
	// ReplaceMoved rewrites Claude Code and Codex hooks that run the same
	// command from another executable that still exists. By default those
	// hooks are kept, so an update that moves the application does not make
	// Codex ask the person to trust its hooks again.
	ReplaceMoved bool
	// ReplaceForeign lets install and uninstall replace or remove marker
	// hooks the application did not write. By default install refuses them
	// with ErrForeignHook and uninstall leaves them.
	ReplaceForeign bool
	// AdoptMatchingArguments adopts unrecorded marker hooks with the same
	// executable file name and matching literal arguments in every command
	// variant for the same event and scope, despite changes to the executable's
	// directory, quoting, or, in a Windows command, case and extension. It applies to install, check, and
	// uninstall. Script profiles ignore this option.
	AdoptMatchingArguments bool
	// AllowInPlaceOnBusy falls back to overwriting an existing regular config
	// file in place when atomic replacement fails with EBUSY (for example, on
	// a single-file container bind mount). By default atomic replacement fails
	// closed.
	AllowInPlaceOnBusy bool
}

// Result reports the planned or completed config mutation. Data contains the
// complete resulting config and can be used by command-line dump operations.
// Data is nil when an uninstall removes a kit-owned config file, such as Pi's
// extension module once no application's hooks remain. Foreign lists the
// marker hooks the application did not write and left in place.
type Result struct {
	Agent      Agent
	ConfigPath string
	Changed    bool
	Data       []byte
	Foreign    []ForeignHook

	state ownershipState
}

// PlanInstall computes an install without writing the config file. Marker
// hooks the application did not write return ErrForeignHook, listed in
// Result.Foreign, unless ReplaceForeign is set.
func PlanInstall(agent Agent, opts InstallOptions) (Result, error) {
	spec, path, hooks, opts, argv, err := prepareRegistration(agent, opts)
	if err != nil {
		return Result{}, err
	}
	owner, err := newOwnership(spec, path, opts)
	if err != nil {
		return Result{}, err
	}
	data, changed, err := planConfig(
		spec, path, owner, opts.Command, opts.CommandWindows, argv, hooks, false, opts.WorkspaceDir, opts.ReplaceMoved,
	)
	if err != nil {
		return Result{}, err
	}
	if len(owner.foreign) > 0 {
		return Result{Agent: agent, ConfigPath: path, Foreign: owner.foreign}, ErrForeignHook
	}
	return Result{Agent: agent, ConfigPath: path, Changed: changed, Data: data, state: owner.state(false, changed)}, nil
}

func prepareRegistration(agent Agent, opts InstallOptions) (profileSpec, string, []nativeHook, InstallOptions, []string, error) {
	opts.Marker = strings.TrimSpace(opts.Marker)
	commands, err := resolveCommands(opts)
	if err != nil {
		return profileSpec{}, "", nil, opts, nil, err
	}
	spec, ok := profiles[agent]
	if !ok {
		return profileSpec{}, "", nil, opts, nil, fmt.Errorf("unsupported agent hook integration %q", agent)
	}
	if spec.windowsCommandStyle == windowsCommandNested && commands.Windows != "" && commands.PowerShell == "" {
		return profileSpec{}, "", nil, opts, nil, fmt.Errorf(
			"%s runs Windows hooks in PowerShell; set CommandPowerShell instead of CommandWindows",
			spec.profile.DisplayName,
		)
	}
	opts.Command, opts.CommandWindows = profileCommands(spec, commands)
	argv, err := execArgv(spec, opts)
	if err != nil {
		return profileSpec{}, "", nil, opts, nil, err
	}
	if argv != nil {
		// Removal matches the written argv joined by spaces, so validate that.
		opts.Command = strings.Join(argv, " ")
	}
	spec, path, hooks, err := prepareInstall(agent, opts)
	if err != nil {
		return profileSpec{}, "", nil, opts, nil, err
	}
	return spec, path, hooks, opts, argv, nil
}

// execArgv returns the argv to write in exec form, or nil when the profile
// writes a command string on this platform.
func execArgv(spec profileSpec, opts InstallOptions) ([]string, error) {
	executable := strings.TrimSpace(opts.Executable)
	if spec.format == formatScript && executable == "" {
		return nil, fmt.Errorf(
			"%s hooks need Executable and Arguments; a raw command needs a shell",
			spec.profile.DisplayName,
		)
	}
	if spec.format != formatScript && (executable == "" ||
		spec.windowsCommandStyle != windowsCommandExec || runtime.GOOS != "windows") {
		return nil, nil
	}
	// Node refuses to spawn .cmd and .bat files without a shell:
	// https://nodejs.org/en/blog/vulnerability/april-2024-security-releases-2
	if ext := filepath.Ext(executable); runtime.GOOS == "windows" &&
		(strings.EqualFold(ext, ".cmd") || strings.EqualFold(ext, ".bat")) {
		return nil, fmt.Errorf(
			"%s hooks on Windows cannot run %s shim %s without a shell; "+
				"pass the executable it launches",
			spec.profile.DisplayName, ext, executable,
		)
	}
	return append([]string{executable}, opts.Arguments...), nil
}

// Install merges the application's hooks into the selected agent config.
// Callers must serialize concurrent mutations of the same config path.
func Install(agent Agent, opts InstallOptions) (Result, error) {
	result, err := PlanInstall(agent, opts)
	if err != nil {
		return result, err
	}
	// Record the old and new entries before the config. A record published
	// without being durable still lets the config write proceed.
	state := result.state
	var published error
	if err := state.write(state.before, state.interim); err != nil {
		if !errors.Is(err, atomicfile.ErrPublished) {
			return Result{}, err
		}
		published = err
	}
	if result.Changed {
		if err := writeConfig(result.ConfigPath, result.Data, opts.AllowInPlaceOnBusy); err != nil {
			if errors.Is(err, atomicfile.ErrPublished) {
				return result, err
			}
			if errors.Is(err, configfile.ErrUncertainState) {
				// File contents on disk are uncertain; keep the interim
				// sidecar covering both old and new entries.
				return Result{}, err
			}
			// Config was not published; roll back the interim sidecar so
			// unwritten new entries are not left marked as owned.
			if rbErr := state.write(state.interim, state.before); rbErr != nil {
				return Result{}, errors.Join(err, rbErr)
			}
			return Result{}, err
		}
	}
	if err := state.write(state.interim, state.after); err != nil {
		return result, err
	}
	return result, published
}

// PlanUninstall computes removal of the marker commands the application
// recorded writing without writing the config file; with no record, of those
// identical to the registration Executable or Command describes; with
// ReplaceForeign, of all of them. Other marker commands stay and are returned
// in Result.Foreign with ErrForeignHook. A missing config is a no-op.
func PlanUninstall(agent Agent, opts InstallOptions) (Result, error) {
	spec, ok := profiles[agent]
	if !ok {
		return Result{}, fmt.Errorf("unsupported agent hook integration %q", agent)
	}
	opts.Marker = strings.TrimSpace(opts.Marker)
	if opts.Marker == "" {
		return Result{}, errors.New("agent hook marker is required")
	}
	var (
		path  string
		argv  []string
		hooks []nativeHook
		err   error
	)
	if strings.TrimSpace(opts.Executable) != "" || strings.TrimSpace(opts.Command) != "" {
		spec, path, hooks, opts, argv, err = prepareRegistration(agent, opts)
	} else {
		path, err = resolveConfigPath(agent, opts.ConfigPath)
	}
	if err != nil {
		return Result{}, err
	}
	owner, err := newOwnership(spec, path, opts)
	if err != nil {
		return Result{}, err
	}
	data, changed, err := planConfig(spec, path, owner, opts.Command, opts.CommandWindows, argv, hooks, true, opts.WorkspaceDir, opts.ReplaceMoved)
	if err != nil {
		return Result{}, err
	}
	result := Result{Agent: agent, ConfigPath: path, Changed: changed, Data: data, Foreign: owner.foreign, state: owner.state(true, changed)}
	if len(result.Foreign) > 0 {
		return result, ErrForeignHook
	}
	return result, nil
}

// Uninstall removes the commands PlanUninstall selects, preserving other
// hooks, then drops the application's record. It deletes a kit-owned config
// file, such as Pi's extension module, once no hooks remain.
// Callers must serialize concurrent mutations of the same config path.
func Uninstall(agent Agent, opts InstallOptions) (Result, error) {
	result, err := PlanUninstall(agent, opts)
	if err != nil && !errors.Is(err, ErrForeignHook) {
		return result, err
	}
	foreignErr := err
	state := result.state
	var published error
	if err := state.write(state.before, state.interim); err != nil {
		if !errors.Is(err, atomicfile.ErrPublished) {
			return Result{}, err
		}
		published = err
	}
	if result.Changed {
		if result.Data == nil {
			if err := os.Remove(result.ConfigPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				rmErr := fmt.Errorf("remove agent hook config %s: %w", result.ConfigPath, err)
				if rbErr := state.write(state.interim, state.before); rbErr != nil {
					return Result{}, errors.Join(rmErr, rbErr)
				}
				return Result{}, rmErr
			}
		} else if err := writeConfig(result.ConfigPath, result.Data, opts.AllowInPlaceOnBusy); err != nil {
			if errors.Is(err, atomicfile.ErrPublished) {
				_ = state.write(state.interim, state.after)
				return result, err
			}
			if errors.Is(err, configfile.ErrUncertainState) {
				return Result{}, err
			}
			if rbErr := state.write(state.interim, state.before); rbErr != nil {
				return Result{}, errors.Join(err, rbErr)
			}
			return Result{}, err
		}
	}
	// Drop or finalize the record after the config, so a failed write leaves it.
	if err := state.write(state.interim, state.after); err != nil {
		if result.Changed {
			return result, err
		}
		return Result{}, err
	}
	return result, errors.Join(foreignErr, published)
}

func prepareInstall(agent Agent, opts InstallOptions) (profileSpec, string, []nativeHook, error) {
	spec, ok := profiles[agent]
	if !ok {
		return profileSpec{}, "", nil, fmt.Errorf("unsupported agent hook integration %q", agent)
	}
	command := strings.TrimSpace(opts.Command)
	if command == "" {
		return profileSpec{}, "", nil, errors.New("agent hook command is required")
	}
	marker := strings.TrimSpace(opts.Marker)
	if marker == "" {
		return profileSpec{}, "", nil, errors.New("agent hook marker is required")
	}
	if !strings.Contains(command, marker) {
		return profileSpec{}, "", nil, errors.New("agent hook command must contain its ownership marker")
	}
	path, err := resolveConfigPath(agent, opts.ConfigPath)
	if err != nil {
		return profileSpec{}, "", nil, err
	}

	hooks := opts.Hooks
	if len(hooks) == 0 {
		hooks = make([]Hook, 0, len(spec.profile.SupportedEvents))
		for _, event := range spec.profile.SupportedEvents {
			hooks = append(hooks, Hook{Event: event})
		}
	}
	nativeHooks := make([]nativeHook, 0, len(hooks))
	seen := make(map[string]struct{}, len(hooks))
	for _, hook := range hooks {
		if !slices.Contains(spec.profile.SupportedEvents, hook.Event) {
			return profileSpec{}, "", nil, fmt.Errorf("%s does not support %s hooks", spec.profile.DisplayName, hook.Event)
		}
		if hook.Timeout < 0 || hook.Timeout%spec.timeoutUnit != 0 {
			return profileSpec{}, "", nil, fmt.Errorf(
				"%s hook timeout must be a non-negative multiple of %s",
				hook.Event, spec.timeoutUnit,
			)
		}
		timeout := int(hook.Timeout / spec.timeoutUnit)
		if spec.format == formatHermesYAML && hook.Timeout > 300*time.Second {
			return profileSpec{}, "", nil, errors.New("Hermes hook timeout must not exceed 300 seconds")
		}
		matcher := strings.TrimSpace(hook.Matcher)
		if spec.format == formatScript && matcher != "" &&
			(matcher != ToolBash || !slices.Contains(spec.scriptMatcherEvents, hook.Event)) {
			if len(spec.scriptMatcherEvents) > 0 {
				return profileSpec{}, "", nil, fmt.Errorf("%s hooks accept the Bash matcher only on tool events", spec.profile.DisplayName)
			}
			return profileSpec{}, "", nil, fmt.Errorf("%s hooks do not support matchers", spec.profile.DisplayName)
		}
		matcher = nativeMatcher(spec, matcher)
		if spec.format == formatHermesYAML && matcher != "" &&
			hook.Event != EventPreToolUse && hook.Event != EventPostToolUse {
			return profileSpec{}, "", nil, errors.New("Hermes only supports matchers on PreToolUse and PostToolUse hooks")
		}
		key := string(hook.Event) + "\x00" + matcher
		if _, exists := seen[key]; exists {
			return profileSpec{}, "", nil, fmt.Errorf("duplicate %s hook matcher %q", hook.Event, hook.Matcher)
		}
		seen[key] = struct{}{}
		nativeHooks = append(nativeHooks, nativeHook{
			event: hook.Event, name: nativeEventName(spec, hook.Event),
			matcher: matcher, timeout: timeout, statusMessage: hook.StatusMessage,
		})
	}
	return spec, path, nativeHooks, nil
}

type nativeHook struct {
	event         Event
	name          string
	matcher       string
	timeout       int
	statusMessage string
}

func resolveConfigPath(agent Agent, override string) (string, error) {
	if path := strings.TrimSpace(override); path != "" {
		return path, nil
	}
	return ConfigPath(agent)
}

func planConfig(
	spec profileSpec,
	path string,
	owner *ownership,
	command, commandWindows string,
	argv []string,
	hooks []nativeHook,
	uninstall bool, dir string, replaceMoved bool,
) ([]byte, bool, error) {
	switch spec.format {
	case formatNestedJSON:
		return planNestedJSONConfig(spec, path, owner, command, commandWindows, argv, hooks, uninstall, dir, replaceMoved)
	case formatDirectJSON:
		return planDirectJSONConfig(
			spec, path, owner, command, commandWindows, hooks, uninstall,
		)
	case formatHermesYAML:
		return planHermesConfig(path, owner, command, hooks, uninstall)
	case formatScript:
		return planScriptConfig(spec, path, owner, argv, hooks, uninstall)
	case formatAgyJSON:
		plan, err := planAgyJSONConfig(path, owner, command, hooks, uninstall)
		return plan.data, plan.changed, err
	default:
		return nil, false, errors.New("unsupported agent hook config format")
	}
}

func writeConfig(path string, data []byte, allowInPlaceOnBusy bool) error {
	writePath := path
	followLink := false
	var targetInfo fs.FileInfo
	opts := []atomicfile.Option{
		atomicfile.WithPerm(0o600),
		atomicfile.WithPreserveMode(),
		atomicfile.WithPreserveOwner(),
	}
	info, err := os.Lstat(path)
	switch {
	case err == nil && info.Mode()&os.ModeSymlink != 0:
		// Write through the original path so atomicfile resolves the link
		// chain again at commit and refuses if it was retargeted. Follow
		// links only here: a path that was not a link keeps atomicfile's
		// default, which refuses a link swapped in before the write.
		followLink = true
		opts = append(opts, atomicfile.WithFollowLink())
		writePath, err = pathresolve.EvalSymlinks(path)
		if err != nil {
			return fmt.Errorf("resolve agent hook config symlink %s: %w", path, err)
		}
		if resolvedInfo, statErr := os.Lstat(writePath); statErr == nil && resolvedInfo.Mode().IsRegular() {
			targetInfo = resolvedInfo
		}
	case err == nil && info.Mode().IsRegular():
		targetInfo = info
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("inspect agent hook config %s: %w", path, err)
	}
	dir := filepath.Dir(writePath)
	if err := configfile.MkdirAllPreserveOwner(dir, 0o700); err != nil {
		return fmt.Errorf("create agent hook config directory %s: %w", dir, err)
	}
	if err := writeAtomicFile(path, data, opts...); err != nil {
		if allowInPlaceOnBusy && configfile.IsReplaceBusyError(err) {
			if ipErr := configfile.WriteInPlace(path, data, followLink, writePath, targetInfo, nil); ipErr != nil {
				return fmt.Errorf("replace agent hook config %s in place after EBUSY: %w", path, ipErr)
			}
			return nil
		}
		return fmt.Errorf("replace agent hook config %s: %w", path, err)
	}
	return nil
}

var writeAtomicFile = atomicfile.WriteFile
