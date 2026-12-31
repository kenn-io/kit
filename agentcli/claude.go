package agentcli

import (
	"fmt"
	"runtime"
	"strings"
	"unicode"
	"unicode/utf8"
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

// EscapeClaudeMentions escapes @ mentions whose paths start with / or ~
// or contain a .. component. It checks only the path text and doesn't
// follow symlinks. On Windows, it escapes paths with drive letters and
// treats backslashes as separators, so it also escapes C# strings like @"\d+".
// The Claude adapter already applies this to prompt text.
func EscapeClaudeMentions(text string) string {
	return escapeMentions(text, runtime.GOOS == "windows")
}

func escapeMentions(text string, windows bool) string {
	var escaped strings.Builder
	done := 0
	// Cache the end and rightmost ".." component of the current unquoted
	// mention span. Multiple @ marks inside one non-whitespace span (such as
	// after "、", U+0085, or "\ ") share the same end, so scanning each span
	// once keeps runtime linear in len(text).
	spanEnd := 0
	lastDotDot := -1
	for pos := 0; pos < len(text); {
		rel := strings.IndexByte(text[pos:], '@')
		if rel < 0 {
			break
		}
		at := pos + rel
		start := at + 1
		pos = start
		if !isMentionStart(text, at) {
			continue
		}
		leave := false
		if start < len(text) && text[start] == '"' {
			quoted := text[start+1:]
			if end := strings.IndexByte(quoted, '"'); end >= 0 {
				quoted = quoted[:end]
			}
			leave = leavesFolder(quoted, windows)
		}
		if !leave {
			if start >= spanEnd {
				spanEnd = findUnquotedEnd(text, start)
				if idx := lastDotDotIndex(text[start:spanEnd], windows); idx >= 0 {
					lastDotDot = start + idx
				} else {
					lastDotDot = -1
				}
			}
			leave = startsOutsideFolder(text[start:spanEnd], windows) || lastDotDot > start
		}
		if leave {
			escaped.WriteString(text[done:at])
			escaped.WriteString(`\@`)
			done = start
		}
	}
	if done == 0 {
		return text
	}
	escaped.WriteString(text[done:])
	return escaped.String()
}

// isMentionStart reports whether the @ at text[at] can start a mention in
// Claude Code 2.1.358: at the start of text, after white space, or after a
// few full-width marks.
func isMentionStart(text string, at int) bool {
	if at == 0 {
		return true
	}
	r, _ := utf8.DecodeLastRuneInString(text[:at])
	switch r {
	case '\ufeff', '、', '。', '！', '？':
		return true
	}
	return unicode.IsSpace(r)
}

// leavesFolder reports whether path can lead out of the working folder: it is
// absolute, in the home folder, on a Windows drive, or has a ".." component.
func leavesFolder(path string, windows bool) bool {
	return startsOutsideFolder(path, windows) || lastDotDotIndex(path, windows) >= 0
}

func startsOutsideFolder(path string, windows bool) bool {
	if path == "" {
		return false
	}
	if path[0] == '/' || path[0] == '~' {
		return true
	}
	if windows {
		if path[0] == '\\' {
			return true
		}
		if len(path) > 1 && path[1] == ':' && (('A' <= path[0] && path[0] <= 'Z') || ('a' <= path[0] && path[0] <= 'z')) {
			return true
		}
	}
	return len(path) >= 2 && path[0] == '.' && path[1] == '.' && (len(path) == 2 || isPathSep(path[2], windows))
}

// findUnquotedEnd returns the byte index in text where the unquoted @path
// mention starting at start ends. It stops at the first whitespace character
// where Claude Code also ends a mention, skipping backslash-escaped ASCII
// spaces ("\ ") that Claude Code keeps inside an unquoted path.
func findUnquotedEnd(text string, start int) int {
	for i := start; i < len(text); {
		b := text[i]
		if b < utf8.RuneSelf {
			if b == ' ' && i > start && text[i-1] == '\\' {
				i++
				continue
			}
			if isMentionEndSpace(rune(b)) {
				return i
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if isMentionEndSpace(r) {
			return i
		}
		i += size
	}
	return len(text)
}

// isMentionEndSpace reports whether r ends an unquoted @path mention in Claude
// Code. JavaScript's \s excludes U+0085 (NEL), which unicode.IsSpace includes;
// U+FEFF (BOM) is also excluded as a fail-closed choice in case invisible
// characters are stripped before mention parsing.
func isMentionEndSpace(r rune) bool {
	return r != '\u0085' && unicode.IsSpace(r)
}

func isPathSep(b byte, windows bool) bool {
	return b == '/' || (windows && b == '\\')
}

// lastDotDotIndex returns the starting byte offset in path of the rightmost
// ".." component, or -1 if path has none.
func lastDotDotIndex(path string, windows bool) int {
	end := len(path)
	for i := len(path); i >= 0; i-- {
		if i == 0 || isPathSep(path[i-1], windows) {
			if end-i == 2 && path[i] == '.' && path[i+1] == '.' {
				return i
			}
			end = i - 1
		}
	}
	return -1
}

func buildClaude(a *adapter, sessionID string, request Request) (Invocation, error) {
	mode := request.Mode
	request.Prompt.Text = EscapeClaudeMentions(request.Prompt.Text)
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
