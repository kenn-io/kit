package agentcli

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// NewClaude returns an adapter with the configured executable and arguments.
func NewClaude(command Command) (Adapter, error) {
	return newAdapter(Claude, command, "claude", claudeCapabilities, buildClaude)
}

var claudeCapabilities = Capabilities{
	Modes:                 []Mode{Interactive, NonInteractive},
	Resume:                true,
	OutputFormats:         []OutputFormat{OutputText, OutputJSON, OutputJSONL},
	JSONSchemaInline:      true,
	Model:                 true,
	ReasoningLevels:       []ReasoningLevel{ReasoningLow, ReasoningMedium, ReasoningHigh, ReasoningXHigh, ReasoningMaximum},
	ApprovalModes:         []ApprovalMode{ApprovalOnRequest, ApprovalNever, ApprovalBypass},
	Tools:                 ToolCapabilities{AllowList: true, DenyList: true, DisableBuiltIns: true},
	DisableSkills:         true,
	DisableHooks:          DisableAllCustomizations,
	DisableSessionStorage: true,
}

// mentionStart matches an @ where Claude Code 2.1.358 expands a mention: at the
// start, after white space, and after a few full-width marks.
var mentionStart = regexp.MustCompile(`(?:^|[\s\v\p{Z}\x{feff}\x{85}、。！？])@`)

// quotedRoot matches a Windows path without a drive, such as \Users\me, but not
// a regular expression in a C# string, such as @"\d+".
var quotedRoot = regexp.MustCompile(`^\\(?:\\|\.\\|[^\\*+?{}\[\]|^$]{2,}\\)`)

// escapeMentions keeps Claude Code from sending a file that the prompt text
// mentions, which it does even without tools. Mentions inside the working
// folder stay as written: they look like code, such as @property, and the
// agent can read those files anyway.
func escapeMentions(text string) string {
	var escaped strings.Builder
	done := 0
	for _, match := range mentionStart.FindAllStringIndex(text, -1) {
		if leavesFolder(text[match[1]:]) {
			escaped.WriteString(text[done:match[1]-1] + `\@`)
			done = match[1]
		}
	}
	return escaped.String() + text[done:]
}

// leavesFolder reports whether the path at the start of text can lead out of
// the working folder: it is absolute, in the home folder, or has a parent step.
func leavesFolder(text string) bool {
	path := text[:min(len(text), 4096)] // Longer paths cannot be opened.
	pattern := false
	if quoted, ok := strings.CutPrefix(path, `"`); ok {
		path, _, _ = strings.Cut(quoted, `"`)
		pattern = strings.HasPrefix(path, `\`) && !quotedRoot.MatchString(path)
	} else if end := strings.IndexFunc(path, unicode.IsSpace); end >= 0 {
		path = path[:end]
	}
	path = strings.ReplaceAll(path, `\`, "/")
	drive := len(path) > 1 && path[1] == ':' && unicode.IsLetter(rune(path[0]))
	return drive || strings.HasPrefix(path, "/") && !pattern || strings.HasPrefix(path, "~") ||
		slices.Contains(strings.Split(path, "/"), "..")
}

func buildClaude(a *adapter, sessionID string, request Request) (Invocation, error) {
	mode := request.Mode
	request.Prompt.Text = escapeMentions(request.Prompt.Text)
	args := a.base()
	if err := validateClaudeRequest(mode, request); err != nil {
		return Invocation{}, err
	}
	if mode == NonInteractive {
		args = append(args, "--print")
	}
	if request.OutputFormat != OutputDefault && request.OutputFormat != OutputText {
		format := string(request.OutputFormat)
		if request.OutputFormat == OutputJSONL {
			format = "stream-json"
			args = append(args, "--verbose")
		}
		args = append(args, "--output-format", format)
	}
	if request.Schema.Inline != "" {
		args = append(args, "--json-schema", request.Schema.Inline)
	}
	if request.Model != "" {
		args = append(args, "--model", request.Model)
	}
	if request.Reasoning != ReasoningDefault {
		args = append(args, "--effort", reasoningValue(request.Reasoning))
	}
	if sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	if request.DisableHooks {
		args = append(args, "--safe-mode")
	} else if request.DisableSkills {
		args = append(args, "--disable-slash-commands")
	}
	if request.DisableSessionStorage {
		args = append(args, "--no-session-persistence")
	}
	if request.Approval == ApprovalBypass {
		args = append(args, "--dangerously-skip-permissions")
	} else if request.Approval != ApprovalDefault {
		permissionMode := "manual"
		if request.Approval == ApprovalNever {
			permissionMode = "dontAsk"
		}
		args = append(args, "--permission-mode", permissionMode)
	}
	if request.DisableBuiltInTools {
		args = append(args, "--tools", "")
	} else if len(request.AllowedTools) != 0 {
		args = append(args, "--allowedTools", strings.Join(request.AllowedTools, ","))
	}
	if len(request.DeniedTools) != 0 {
		args = append(args, "--disallowedTools", strings.Join(request.DeniedTools, ","))
	}
	var stdin *string
	var err error
	if mode == Interactive {
		if request.Prompt.Text != "" {
			args = append(args, "--")
		}
		args, err = appendArgumentPrompt(args, request.Prompt, false)
	} else {
		stdin, err = stdinPrompt(request.Prompt)
	}
	if err != nil {
		return Invocation{}, fmt.Errorf("build %s invocation: %w", Claude, err)
	}
	return Invocation{Argv: args, Stdin: stdin}, nil
}

func validateClaudeRequest(mode Mode, request Request) error {
	if request.DisableBuiltInTools && len(request.AllowedTools) != 0 {
		return fmt.Errorf("agent %q cannot disable built-in tools and set an allowed tool list", Claude)
	}
	if mode == Interactive {
		if request.Schema.Inline != "" || request.DisableSessionStorage {
			return unsupported(Claude, mode, "automation-only output controls", "", "use noninteractive mode")
		}
	}
	return nil
}
