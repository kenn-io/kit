package agentcli

import (
	"fmt"
)

// NewCopilot returns an adapter with the configured executable and arguments.
func NewCopilot(command Command) (Adapter, error) {
	return newAdapter(Copilot, command, "copilot", copilotCapabilities, buildCopilot)
}

var copilotCapabilities = Capabilities{
	Modes: []Mode{Interactive, NonInteractive}, Resume: true,
	OutputFormats:      []OutputFormat{OutputText, OutputJSONL},
	Model:              true,
	ReasoningLevels:    []ReasoningLevel{ReasoningLow, ReasoningMedium, ReasoningHigh, ReasoningXHigh, ReasoningMaximum},
	ApprovalModes:      []ApprovalMode{ApprovalBypass},
	Tools:              ToolCapabilities{AllowList: true, DenyList: true},
	DisableBuiltInMCPs: true, DisableContextFiles: true,
}

func buildCopilot(a *adapter, sessionID string, request Request) (Invocation, error) {
	args := a.base()
	if request.Mode == Interactive {
		if err := rejectInteractivePrompt(Copilot, request); err != nil {
			return Invocation{}, err
		}
	} else {
		args = append(args, "--silent")
		// Omit --allow-all-tools when AllowedTools is set so Copilot does not
		// auto-approve tools outside the allowlist.
		if len(request.AllowedTools) == 0 {
			args = append(args, "--allow-all-tools")
		}
	}
	if request.OutputFormat == OutputJSONL {
		args = append(args, "--stream", "off", "--output-format", "json")
	}
	if sessionID != "" {
		args = append(args, "--resume="+sessionID)
	}
	if request.Model != "" {
		args = append(args, "--model", request.Model)
	}
	if request.Reasoning != ReasoningDefault {
		args = append(args, "--reasoning-effort", reasoningValue(request.Reasoning))
	}
	if request.Approval == ApprovalBypass {
		args = append(args, "--allow-all")
	}
	for _, tool := range request.AllowedTools {
		args = append(args, "--allow-tool", tool)
	}
	for _, tool := range request.DeniedTools {
		args = append(args, "--deny-tool", tool)
	}
	if request.DisableBuiltInMCPs {
		args = append(args, "--disable-builtin-mcps")
	}
	if request.DisableContextFiles {
		args = append(args, "--no-custom-instructions")
	}
	stdin, err := stdinPrompt(request.Prompt)
	if err != nil {
		return Invocation{}, fmt.Errorf("build %s invocation: %w", Copilot, err)
	}
	return Invocation{Argv: args, Stdin: stdin}, nil
}
