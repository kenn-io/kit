// Package agentcli builds command lines for
// supported coding-agent CLIs.
//
// The package does not start processes or own terminal, session-storage, or
// persistence concerns. Callers retain those responsibilities and may use the
// returned Stdin value with os/exec when the prompt is delivered over stdin.
// Configured arguments pass through unchanged. Request fields provide portable
// defaults and controls without parsing caller-supplied arguments.
package agentcli

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"unicode/utf16"

	"go.kenn.io/kit/pathenv"
)

// ErrPromptTooLarge reports that a prompt delivered as a command-line argument
// exceeds the safe command-line length limit for the current operating system.
var ErrPromptTooLarge = errors.New("agent prompt exceeds command-line argument limit")

// Test hooks for platform-dependent prompt validation; restored in tests.
var (
	currentGOOS               = runtime.GOOS
	lookPath                  = pathenv.LookPath
	maxArgPromptBytesOverride int
)

func maxArgPromptBytes() int {
	if maxArgPromptBytesOverride > 0 {
		return maxArgPromptBytesOverride
	}
	if currentGOOS == "windows" {
		// Windows CreateProcessW limits the full escaped command line
		// (including the terminating NUL) to 32,767 UTF-16 code units.
		return 32767
	}
	// Stay below Linux's 128 KiB MAX_ARG_STRLEN per-argument limit.
	return 120 * 1024
}

// Name identifies a supported agent CLI family.
type Name string

const (
	Codex    Name = "codex"
	Claude   Name = "claude"
	Pi       Name = "pi"
	Gemini   Name = "gemini"
	Copilot  Name = "copilot"
	OpenCode Name = "opencode"
	Cursor   Name = "cursor"
	Kilo     Name = "kilo"
	Kiro     Name = "kiro"
	Droid    Name = "droid"
	Hermes   Name = "hermes"
	Muse     Name = "muse"
	Qwen     Name = "qwen"
	Agy      Name = "agy"
)

var supportedNames = []Name{Codex, Claude, Gemini, Copilot, OpenCode, Cursor, Kiro, Kilo, Droid, Pi, Hermes, Qwen, Muse, Agy}

// Names returns the CLI families with concrete adapters.
func Names() []Name {
	return slices.Clone(supportedNames)
}

// New returns the concrete adapter for name.
func New(name Name, command Command) (Adapter, error) {
	switch name {
	case Codex:
		return NewCodex(command)
	case Claude:
		return NewClaude(command)
	case Gemini:
		return NewGemini(command)
	case Copilot:
		return NewCopilot(command)
	case OpenCode:
		return NewOpenCode(command)
	case Cursor:
		return NewCursor(command)
	case Kiro:
		return NewKiro(command)
	case Kilo:
		return NewKilo(command)
	case Droid:
		return NewDroid(command)
	case Pi:
		return NewPi(command)
	case Hermes:
		return NewHermes(command)
	case Qwen:
		return NewQwen(command)
	case Muse:
		return NewMuse(command)
	case Agy:
		return NewAgy(command)
	default:
		return nil, fmt.Errorf("unsupported agent CLI %q", name)
	}
}

// Mode selects an interactive terminal session or a one-shot invocation.
type Mode string

const (
	Interactive    Mode = "interactive"
	NonInteractive Mode = "noninteractive"
)

// OutputFormat selects the process output contract.
type OutputFormat string

const (
	OutputDefault OutputFormat = ""
	OutputText    OutputFormat = "text"
	OutputJSON    OutputFormat = "json"
	OutputJSONL   OutputFormat = "jsonl"
)

// Prompt is an optional initial or resumed-turn prompt. Its zero value means no
// prompt. Each adapter chooses its CLI's normal argument or stdin transport.
// Files are supported by agents with native file-reference syntax.
type Prompt struct {
	Text  string
	Files []string
}

// ReasoningLevel is the portable subset of agent reasoning controls.
type ReasoningLevel string

const (
	ReasoningDefault ReasoningLevel = ""
	ReasoningLow     ReasoningLevel = "low"
	ReasoningMedium  ReasoningLevel = "medium"
	ReasoningHigh    ReasoningLevel = "high"
	ReasoningXHigh   ReasoningLevel = "xhigh"
	ReasoningMaximum ReasoningLevel = "maximum"
)

// SandboxMode selects restrictions for model-generated commands.
type SandboxMode string

const (
	SandboxDefault          SandboxMode = ""
	SandboxReadOnly         SandboxMode = "read-only"
	SandboxWorkspaceWrite   SandboxMode = "workspace-write"
	SandboxDangerFullAccess SandboxMode = "danger-full-access"
)

// ApprovalMode selects how tool approval requests are handled.
type ApprovalMode string

const (
	ApprovalDefault   ApprovalMode = ""
	ApprovalOnRequest ApprovalMode = "on-request"
	ApprovalNever     ApprovalMode = "never"
	ApprovalBypass    ApprovalMode = "bypass"
)

// AutonomyLevel selects an agent's native tier of unattended actions.
type AutonomyLevel string

const (
	AutonomyDefault AutonomyLevel = ""
	AutonomyLow     AutonomyLevel = "low"
	AutonomyMedium  AutonomyLevel = "medium"
	AutonomyHigh    AutonomyLevel = "high"
)

// JSONSchema configures a CLI's native structured-output mechanism. Codex
// accepts Path, while Claude and Pi accept Inline. Pi additionally requires an
// Extension and OutputPath.
type JSONSchema struct {
	Inline     string
	Path       string
	OutputPath string
	Extension  string
	Fallback   string
}

// Request describes one agent turn. Its zero value requests an interactive
// invocation using the agent's configured defaults. Discovery controls are
// separate because extensions, skills, hooks, MCP servers, and context files
// are distinct concepts in the supported CLIs. Explicit configured command
// options remain the caller's responsibility.
type Request struct {
	Mode                   Mode
	Prompt                 Prompt
	Model                  string
	Provider               string
	Reasoning              ReasoningLevel
	OutputFormat           OutputFormat
	OutputPath             string
	Schema                 JSONSchema
	Sandbox                SandboxMode
	Approval               ApprovalMode
	Autonomy               AutonomyLevel
	AllowedTools           []string
	DeniedTools            []string
	DisableBuiltInTools    bool
	SkillPaths             []string
	DisableSkills          bool
	DisableHooks           bool
	DisableExtensions      bool
	DisablePromptTemplates bool
	DisableThemes          bool
	DisableContextFiles    bool
	DisableBuiltInMCPs     bool
	DisableUserConfig      bool
	DisableSessionStorage  bool
	// TrustWorkspace opts in to trusting an unopened working directory (such as
	// a fresh Git worktree) on agents that otherwise refuse to start without
	// bypassing approvals (Cursor's --trust). Keep false for untrusted
	// checkouts because trusting a folder can load its hooks and MCP servers.
	TrustWorkspace  bool
	ConfigOverrides []string
}

// DisableScope describes what a CLI must turn off to disable hooks.
type DisableScope string

const (
	DisableUnsupported        DisableScope = ""
	DisableHooksOnly          DisableScope = "hooks-only"
	DisableAllCustomizations  DisableScope = "all-customizations"
	DisableExtensionDiscovery DisableScope = "extension-discovery"
)

// ToolCapabilities describes native tool-selection flags.
type ToolCapabilities struct {
	AllowList       bool
	DenyList        bool
	DisableBuiltIns bool
}

// Capabilities reports which Request fields an adapter can honor.
type Capabilities struct {
	Modes                  []Mode
	PromptFiles            bool
	Resume                 bool
	OutputFormats          []OutputFormat
	JSONSchemaInline       bool
	JSONSchemaPath         bool
	JSONSchemaOutputPath   bool
	JSONSchemaExtension    bool
	JSONSchemaFallback     bool
	Model                  bool
	Provider               bool
	ReasoningLevels        []ReasoningLevel
	SandboxModes           []SandboxMode
	ApprovalModes          []ApprovalMode
	AutonomyLevels         []AutonomyLevel
	Tools                  ToolCapabilities
	SkillPaths             bool
	DisableSkills          bool
	DisableHooks           DisableScope
	DisableExtensions      bool
	DisablePromptTemplates bool
	DisableThemes          bool
	DisableContextFiles    bool
	DisableBuiltInMCPs     bool
	DisableUserConfig      bool
	DisableSessionStorage  bool
	TrustWorkspace         bool
	ConfigOverrides        bool
}

// Invocation is a complete argv plus optional stdin content. Argv includes the
// configured executable and its configured options.
type Invocation struct {
	Argv  []string
	Stdin *string
}

// Command identifies an agent executable and arguments included on every
// invocation. Options pass through unchanged, in order, before request-generated
// arguments. Callers own their meaning and any overlap with Request fields.
// A zero Command uses the adapter's default executable and no extra arguments.
type Command struct {
	Executable string
	Options    []string
}

// Adapter builds start and resume invocations for one CLI family.
type Adapter interface {
	Name() Name
	Capabilities() Capabilities
	Start(Request) (Invocation, error)
	Resume(sessionID string, request Request) (Invocation, error)
}

// UnsupportedOptionError reports a requested option that an adapter cannot
// represent without changing its meaning.
type UnsupportedOptionError struct {
	Agent  Name
	Option string
	Value  string
	Mode   Mode
	Hint   string
}

func (e *UnsupportedOptionError) Error() string {
	message := fmt.Sprintf("agent %q does not support %s", e.Agent, e.Option)
	if e.Value != "" {
		message += "=" + fmt.Sprintf("%q", e.Value)
	}
	if e.Mode != "" {
		message += " in " + string(e.Mode) + " mode"
	}
	if e.Hint != "" {
		message += "; " + e.Hint
	}
	return message
}

type adapter struct {
	name         Name
	executable   string
	options      []string
	capabilities Capabilities
	build        func(*adapter, string, Request) (Invocation, error)
}

func newAdapter(name Name, command Command, defaultExecutable string, capabilities Capabilities, build func(*adapter, string, Request) (Invocation, error)) (Adapter, error) {
	executable := command.Executable
	if executable == "" {
		executable = defaultExecutable
	}
	if strings.TrimSpace(executable) == "" {
		return nil, fmt.Errorf("agent %q requires a configured executable", name)
	}
	return &adapter{
		name:         name,
		executable:   executable,
		options:      slices.Clone(command.Options),
		capabilities: capabilities,
		build:        build,
	}, nil
}

func (a *adapter) Name() Name                                { return a.name }
func (a *adapter) Capabilities() Capabilities                { return cloneCapabilities(a.capabilities) }
func (a *adapter) Start(request Request) (Invocation, error) { return a.invoke("", request) }
func (a *adapter) Resume(sessionID string, request Request) (Invocation, error) {
	sessionID, err := validateSessionID(sessionID)
	if err != nil {
		return Invocation{}, err
	}
	return a.invoke(sessionID, request)
}

func (a *adapter) invoke(sessionID string, request Request) (Invocation, error) {
	mode, err := invocationMode(request.Mode)
	if err != nil {
		return Invocation{}, err
	}
	if !slices.Contains(a.capabilities.Modes, mode) {
		return Invocation{}, unsupported(a.name, mode, "mode", string(mode), "choose a mode listed by Capabilities")
	}
	request.Mode = mode
	if err := validateSupportedRequest(a.name, mode, request, a.capabilities); err != nil {
		return Invocation{}, err
	}
	if mode == Interactive && request.OutputFormat != OutputDefault && request.OutputFormat != OutputText {
		return Invocation{}, unsupported(a.name, mode, "output format", string(request.OutputFormat), "use noninteractive mode for machine-readable output")
	}
	for _, values := range []struct {
		name   string
		values []string
	}{
		{"allowed tools", request.AllowedTools},
		{"denied tools", request.DeniedTools},
		{"skill paths", request.SkillPaths},
		{"config overrides", request.ConfigOverrides},
	} {
		if err := validateValues(values.name, values.values); err != nil {
			return Invocation{}, err
		}
	}
	return a.build(a, sessionID, request)
}

func (a *adapter) base() []string {
	return append([]string{a.executable}, a.options...)
}

func invocationMode(mode Mode) (Mode, error) {
	if mode == "" {
		return Interactive, nil
	}
	if mode != Interactive && mode != NonInteractive {
		return "", fmt.Errorf("unknown agent invocation mode %q", mode)
	}
	return mode, nil
}

func validateSessionID(sessionID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" || strings.HasPrefix(sessionID, "-") {
		return "", errors.New("agent resume requires a session ID that does not begin with '-'")
	}
	return sessionID, nil
}

func validateValues(option string, values []string) error {
	for _, value := range values {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("agent %s contains an empty value", option)
		}
	}
	return nil
}

func joinComma(values []string) string {
	return strings.Join(values, ",")
}

func reasoningValue(level ReasoningLevel) string {
	if level == ReasoningMaximum {
		return "max"
	}
	return string(level)
}

func unsupported(name Name, mode Mode, option, value, hint string) error {
	return &UnsupportedOptionError{Agent: name, Option: option, Value: value, Mode: mode, Hint: hint}
}

// rejectInteractivePrompt keeps a prompt out of adapters that build no
// interactive prompt transport, where it would select noninteractive mode.
func rejectInteractivePrompt(name Name, request Request) error {
	if request.Prompt.Text != "" {
		return unsupported(name, Interactive, "prompt", "", "omit the prompt, or use noninteractive mode where Capabilities lists it")
	}
	return nil
}

func validateSupportedRequest(name Name, mode Mode, request Request, capabilities Capabilities) error {
	checks := []struct {
		requested bool
		supported bool
		option    string
		value     string
	}{
		{len(request.Prompt.Files) != 0, capabilities.PromptFiles, "prompt files", ""},
		{request.OutputFormat != OutputDefault, slices.Contains(capabilities.OutputFormats, request.OutputFormat), "output format", string(request.OutputFormat)},
		{request.Schema.Inline != "", capabilities.JSONSchemaInline, "inline JSON schema", ""},
		{request.Schema.Path != "", capabilities.JSONSchemaPath, "JSON schema path", ""},
		{request.OutputPath != "" || request.Schema.OutputPath != "", capabilities.JSONSchemaOutputPath, "output path", ""},
		{request.Schema.Extension != "", capabilities.JSONSchemaExtension, "JSON schema extension", ""},
		{request.Schema.Fallback != "", capabilities.JSONSchemaFallback, "JSON schema fallback", request.Schema.Fallback},
		{request.Model != "", capabilities.Model, "model", request.Model},
		{request.Provider != "", capabilities.Provider, "provider", request.Provider},
		{request.Reasoning != ReasoningDefault, slices.Contains(capabilities.ReasoningLevels, request.Reasoning), "reasoning", string(request.Reasoning)},
		{request.Sandbox != SandboxDefault, slices.Contains(capabilities.SandboxModes, request.Sandbox), "sandbox", string(request.Sandbox)},
		{request.Approval != ApprovalDefault, slices.Contains(capabilities.ApprovalModes, request.Approval), "approval mode", string(request.Approval)},
		{request.Autonomy != AutonomyDefault, slices.Contains(capabilities.AutonomyLevels, request.Autonomy), "autonomy", string(request.Autonomy)},
		{len(request.AllowedTools) != 0, capabilities.Tools.AllowList, "allowed tools", ""},
		{len(request.DeniedTools) != 0, capabilities.Tools.DenyList, "denied tools", ""},
		{request.DisableBuiltInTools, capabilities.Tools.DisableBuiltIns, "disable built-in tools", ""},
		{len(request.SkillPaths) != 0, capabilities.SkillPaths, "skill paths", ""},
		{request.DisableSkills, capabilities.DisableSkills, "disable skills", ""},
		{request.DisableHooks, capabilities.DisableHooks != DisableUnsupported, "disable hooks", ""},
		{request.DisableExtensions, capabilities.DisableExtensions, "disable extensions", ""},
		{request.DisablePromptTemplates, capabilities.DisablePromptTemplates, "disable prompt templates", ""},
		{request.DisableThemes, capabilities.DisableThemes, "disable themes", ""},
		{request.DisableContextFiles, capabilities.DisableContextFiles, "disable context files", ""},
		{request.DisableBuiltInMCPs, capabilities.DisableBuiltInMCPs, "disable built-in MCP servers", ""},
		{request.DisableUserConfig, capabilities.DisableUserConfig, "disable user config", ""},
		{request.DisableSessionStorage, capabilities.DisableSessionStorage, "disable session storage", ""},
		{request.TrustWorkspace, capabilities.TrustWorkspace, "trust workspace", ""},
		{len(request.ConfigOverrides) != 0, capabilities.ConfigOverrides, "config overrides", ""},
	}
	for _, check := range checks {
		if check.requested && !check.supported {
			return unsupported(name, mode, check.option, check.value, "remove this request option or choose an adapter that lists the capability")
		}
	}
	return nil
}

func (a *adapter) appendArgumentPrompt(args []string, prompt Prompt, supportsFiles bool) ([]string, error) {
	if len(prompt.Files) != 0 && !supportsFiles {
		return nil, errors.New("agent does not support prompt file arguments")
	}
	for _, file := range prompt.Files {
		if strings.TrimSpace(file) == "" {
			return nil, errors.New("agent prompt file path is empty")
		}
	}
	promptArgs := make([]string, 0, len(prompt.Files)+1)
	for _, file := range prompt.Files {
		promptArgs = append(promptArgs, "@"+file)
	}
	if prompt.Text != "" {
		promptArgs = append(promptArgs, prompt.Text)
	}
	if err := a.validateArgumentPrompt(args, promptArgs); err != nil {
		return nil, err
	}
	return append(args, promptArgs...), nil
}

func (a *adapter) validateArgumentPrompt(baseArgs, promptArgs []string) error {
	if len(promptArgs) == 0 {
		return nil
	}
	if currentGOOS == "windows" {
		if err := validateWindowsArgumentExecutable(a.name, a.executable); err != nil {
			return err
		}
		limit := maxArgPromptBytes()
		full := slices.Concat(baseArgs, promptArgs)
		if cmdLen := windowsCommandLineUTF16Len(full); cmdLen > limit {
			return fmt.Errorf("agent %q Windows command line (%d UTF-16 units) exceeds %d-unit limit: %w", a.name, cmdLen, limit, ErrPromptTooLarge)
		}
		return nil
	}
	limit := maxArgPromptBytes()
	total := 0
	for _, arg := range promptArgs {
		if len(arg) > limit {
			return fmt.Errorf("agent %q prompt argument (%d bytes) exceeds %d-byte limit: %w", a.name, len(arg), limit, ErrPromptTooLarge)
		}
		total += len(arg)
	}
	if total > limit {
		return fmt.Errorf("agent %q prompt (%d bytes) exceeds %d-byte limit: %w", a.name, total, limit, ErrPromptTooLarge)
	}
	return nil
}

// windowsCommandLineUTF16Len computes the UTF-16 code unit length of the
// CreateProcessW command line (including spaces between arguments and the
// terminating NUL) matching Go's syscall.EscapeArg rules.
func windowsCommandLineUTF16Len(argv []string) int {
	total := 1 // terminating NUL
	for i, arg := range argv {
		if i > 0 {
			total++ // separating space
		}
		total += len(utf16.Encode([]rune(escapeWindowsArg(arg))))
	}
	return total
}

// escapeWindowsArg matches Go's syscall.EscapeArg (src/syscall/exec_windows.go):
// surrounding quotes are added only when s is empty or contains space or tab.
func escapeWindowsArg(s string) string {
	if len(s) == 0 {
		return `""`
	}
	hasSpace := false
	hasQuote := false
	for i := range len(s) {
		switch s[i] {
		case ' ', '\t':
			hasSpace = true
		case '"':
			hasQuote = true
		}
	}
	if !hasSpace && !hasQuote {
		return s
	}
	var b strings.Builder
	if hasSpace {
		b.WriteByte('"')
	}
	slashes := 0
	for i := range len(s) {
		switch s[i] {
		case '\\':
			slashes++
		case '"':
			for range slashes*2 + 1 {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			slashes = 0
		default:
			for range slashes {
				b.WriteByte('\\')
			}
			slashes = 0
			b.WriteByte(s[i])
		}
	}
	if hasSpace {
		for range slashes * 2 {
			b.WriteByte('\\')
		}
		b.WriteByte('"')
	} else {
		for range slashes {
			b.WriteByte('\\')
		}
	}
	return b.String()
}

func validateWindowsArgumentExecutable(name Name, executable string) error {
	trimmed := strings.TrimSpace(executable)
	cleaned := strings.TrimRight(trimmed, ". ")
	ext := filepath.Ext(cleaned)
	if isBatchExt(ext) {
		return fmt.Errorf(
			"agent %q cannot pass prompt arguments to Windows batch file %q; pass the underlying executable or use stdin prompt delivery",
			name, trimmed,
		)
	}
	if strings.ContainsAny(trimmed, `/\`) && !isWindowsAbsPath(trimmed) && ext == "" {
		return fmt.Errorf(
			"agent %q cannot pass prompt arguments to relative extensionless Windows executable %q (cmd.Dir lookup could resolve a batch file); pass an absolute path or explicit .exe",
			name, trimmed,
		)
	}
	if resolved, err := lookPath(trimmed); err == nil && isBatchExt(filepath.Ext(strings.TrimRight(resolved, ". "))) {
		return fmt.Errorf(
			"agent %q cannot pass prompt arguments to Windows batch file %q; pass the underlying executable or use stdin prompt delivery",
			name, resolved,
		)
	}
	return nil
}

func isWindowsAbsPath(p string) bool {
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, `//`) {
		return true
	}
	return len(p) >= 3 &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) &&
		p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

func isBatchExt(ext string) bool {
	return strings.EqualFold(ext, ".cmd") || strings.EqualFold(ext, ".bat")
}

func stdinPrompt(prompt Prompt) (*string, error) {
	if len(prompt.Files) != 0 {
		return nil, errors.New("agent does not support prompt file arguments")
	}
	if prompt.Text == "" {
		return nil, nil
	}
	return new(prompt.Text), nil
}

func cloneCapabilities(capabilities Capabilities) Capabilities {
	capabilities.Modes = slices.Clone(capabilities.Modes)
	capabilities.OutputFormats = slices.Clone(capabilities.OutputFormats)
	capabilities.ReasoningLevels = slices.Clone(capabilities.ReasoningLevels)
	capabilities.SandboxModes = slices.Clone(capabilities.SandboxModes)
	capabilities.ApprovalModes = slices.Clone(capabilities.ApprovalModes)
	capabilities.AutonomyLevels = slices.Clone(capabilities.AutonomyLevels)
	return capabilities
}
