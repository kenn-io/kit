package agentcli

import "fmt"

// NewAgy returns an Antigravity CLI adapter with the configured executable
// and arguments.
//
// Noninteractive agy runs one turn when its prompt arrives on standard input
// with no --print flag; --print would take the prompt as an argument. agy
// updates itself unless AGY_CLI_DISABLE_AUTO_UPDATE=1 is in its environment,
// which callers running a pinned binary unattended should set.
func NewAgy(command Command) (Adapter, error) {
	return newAdapter(Agy, command, "agy", agyCapabilities, buildAgy)
}

var agyCapabilities = Capabilities{
	Modes:           []Mode{Interactive, NonInteractive},
	Resume:          true,
	OutputFormats:   []OutputFormat{OutputText, OutputJSON, OutputJSONL},
	Model:           true,
	ReasoningLevels: []ReasoningLevel{ReasoningLow, ReasoningMedium, ReasoningHigh, ReasoningXHigh, ReasoningMaximum},
	ApprovalModes:   []ApprovalMode{ApprovalBypass},
	DisableSkills:   true,
}

func buildAgy(a *adapter, sessionID string, request Request) (Invocation, error) {
	if request.Mode == Interactive {
		if err := rejectInteractivePrompt(Agy, request); err != nil {
			return Invocation{}, err
		}
		if request.DisableSkills {
			return Invocation{}, unsupported(Agy, Interactive, "disable skills", "", "use noninteractive mode")
		}
	}
	args := a.base()
	switch request.OutputFormat {
	case OutputJSON:
		args = append(args, "--output-format", "json")
	case OutputJSONL:
		args = append(args, "--output-format", "stream-json")
	default:
	}
	if request.Model != "" {
		args = append(args, "--model", request.Model)
	}
	if request.Reasoning != ReasoningDefault {
		args = append(args, "--effort", reasoningValue(request.Reasoning))
	}
	if request.DisableSkills {
		args = append(args, "--disable-slash-commands")
	}
	if request.Approval == ApprovalBypass {
		args = append(args, "--dangerously-skip-permissions")
	}
	if sessionID != "" {
		args = append(args, "--conversation", sessionID)
	}
	stdin, err := stdinPrompt(request.Prompt)
	if err != nil {
		return Invocation{}, fmt.Errorf("build %s invocation: %w", Agy, err)
	}
	return Invocation{Argv: args, Stdin: stdin}, nil
}
