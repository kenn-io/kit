package agenthook

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

func encodeClaudeResponse(spec profileSpec, event Event, value any) (map[string]any, error) {
	if err := validateClaudeStyleOutput(spec, event, value); err != nil {
		return nil, err
	}
	response := map[string]any{}
	specific := map[string]any{"hookEventName": event}
	addSpecific := false
	switch output := value.(type) {
	case SessionStartOutput:
		addCommonOutput(response, output.CommonOutput)
		addSpecific = addValue(specific, "additionalContext", output.AdditionalContext) || addSpecific
		addSpecific = addValue(specific, "initialUserMessage", output.InitialUserMessage) || addSpecific
		addSpecific = addValue(specific, "sessionTitle", output.SessionTitle) || addSpecific
		if len(output.WatchPaths) > 0 {
			specific["watchPaths"] = output.WatchPaths
			addSpecific = true
		}
		if output.ReloadSkills {
			specific["reloadSkills"] = true
			addSpecific = true
		}
	case UserPromptSubmitOutput:
		if err := validateClaudeStyleDecision(spec, event, output.Decision); err != nil {
			return nil, err
		}
		addCommonOutput(response, output.CommonOutput)
		addDecision(response, output.Decision, output.Reason)
		addSpecific = addValue(specific, "additionalContext", output.AdditionalContext) || addSpecific
		addSpecific = addValue(specific, "sessionTitle", output.SessionTitle) || addSpecific
		if output.SuppressOriginalPrompt {
			specific["suppressOriginalPrompt"] = true
			addSpecific = true
		}
	case PreToolUseOutput:
		if err := validateClaudeStylePreToolUse(spec, output); err != nil {
			return nil, err
		}
		addCommonOutput(response, output.CommonOutput)
		decision := output.PermissionDecision
		if spec.profile.Agent == AgentCodex {
			// Codex requires permissionDecision:"allow" whenever updatedInput
			// is present, and rejects permissionDecision:"allow" without
			// updatedInput (discarding additionalContext too):
			// https://github.com/openai/codex/blob/main/codex-rs/hooks/src/engine/output_parser.rs
			switch {
			case len(output.UpdatedInput) > 0 && decision == "":
				decision = PermissionDecisionAllow
			case len(output.UpdatedInput) == 0 && decision == PermissionDecisionAllow:
				decision = ""
			}
		}
		addSpecific = addValue(specific, "permissionDecision", decision) || addSpecific
		addSpecific = addValue(specific, "permissionDecisionReason", output.PermissionDecisionReason) || addSpecific
		addSpecific = addRaw(specific, "updatedInput", output.UpdatedInput) || addSpecific
		addSpecific = addValue(specific, "additionalContext", output.AdditionalContext) || addSpecific
	case PostToolUseOutput:
		if err := validateClaudeStyleDecision(spec, event, output.Decision); err != nil {
			return nil, err
		}
		addCommonOutput(response, output.CommonOutput)
		addDecision(response, output.Decision, output.Reason)
		if spec.profile.Agent == AgentQwen && (output.Decision == DecisionBlock || output.Decision == DecisionDeny) && len(output.UpdatedToolOutput) == 0 {
			// Without a replacement, Qwen withholds the result only for this combination:
			// https://github.com/QwenLM/qwen-code/blob/main/docs/users/features/hooks.md#posttooluse
			response["continue"] = false
			response["stopReason"] = cmp.Or(output.StopReason, output.Reason)
		}
		addSpecific = addValue(specific, "additionalContext", output.AdditionalContext) || addSpecific
		addSpecific = addRaw(specific, "updatedToolOutput", output.UpdatedToolOutput) || addSpecific
		addSpecific = addRaw(specific, "updatedMCPToolOutput", output.UpdatedMCPToolOutput) || addSpecific
	case PostToolUseFailureOutput:
		addCommonOutput(response, output.CommonOutput)
		addSpecific = addValue(specific, "additionalContext", output.AdditionalContext)
	case PermissionRequestOutput:
		addCommonOutput(response, output.CommonOutput)
		if output.Decision != nil {
			specific["decision"] = output.Decision
			addSpecific = true
		}
	case NotificationOutput:
		addCommonOutput(response, output.CommonOutput)
	case InterruptOutput:
		return response, nil
	case StopOutput:
		if err := validateClaudeStyleDecision(spec, event, output.Decision); err != nil {
			return nil, err
		}
		addCommonOutput(response, output.CommonOutput)
		addDecision(response, output.Decision, output.Reason)
		addSpecific = addValue(specific, "additionalContext", output.AdditionalContext)
	case SessionEndOutput:
		addCommonOutput(response, output.CommonOutput)
	default:
		return nil, fmt.Errorf("unexpected typed output %T", value)
	}
	if addSpecific {
		response["hookSpecificOutput"] = specific
	}
	return response, nil
}

// validateClaudeStyleOutput refuses fields that the agent would ignore. Codex
// and Muse Code discard the whole answer for them, a block included:
// https://github.com/openai/codex/blob/main/codex-rs/hooks/src/engine/output_parser.rs
// Muse Code documents no answer format; these rules come from running 1.5.5.
func validateClaudeStyleOutput(spec profileSpec, event Event, value any) error {
	agent := spec.profile.Agent
	if output, ok := value.(SessionStartOutput); ok && (agent == AgentClaude || agent == AgentQwen) &&
		output.Continue != nil && !*output.Continue {
		// https://code.claude.com/docs/en/hooks#decision-control
		return fmt.Errorf("%s does not support continue=false on SessionStart", spec.profile.DisplayName)
	}
	muse := agent == AgentMuse
	if output, ok := value.(PostToolUseOutput); ok && (muse || agent == AgentCodex || agent == AgentDroid) &&
		(len(output.UpdatedToolOutput) > 0 || len(output.UpdatedMCPToolOutput) > 0) {
		return fmt.Errorf("unsupported %s output fields", event)
	}
	if output, ok := value.(PostToolUseOutput); ok && agent == AgentQwen && !isBlock(output.Decision) &&
		len(output.UpdatedMCPToolOutput) > 0 && len(output.UpdatedToolOutput) == 0 {
		return errors.New("Qwen Code reads only updatedToolOutput, also for MCP tools")
	}
	if !muse && agent != AgentCodex {
		return nil
	}
	var common CommonOutput
	unsupported := false
	switch output := value.(type) {
	case SessionStartOutput:
		common = output.CommonOutput
		unsupported = output.InitialUserMessage != "" || output.SessionTitle != "" || len(output.WatchPaths) > 0 || output.ReloadSkills
	case UserPromptSubmitOutput:
		common = output.CommonOutput
		unsupported = output.SessionTitle != "" || output.SuppressOriginalPrompt
	case PreToolUseOutput:
		common = output.CommonOutput
		unsupported = common.StopReason != "" || common.SuppressOutput && !muse || common.Continue != nil && muse
	case PermissionRequestOutput:
		common = output.CommonOutput
		unsupported = common.Continue != nil && (muse || !*common.Continue) || common.StopReason != "" || common.SuppressOutput && !muse
		if decision := output.Decision; decision != nil {
			unsupported = unsupported || len(decision.UpdatedInput) > 0 || len(decision.UpdatedPermissions) > 0 || decision.Interrupt
		}
	case PostToolUseOutput:
		common = output.CommonOutput
		stops := common.Continue != nil && !*common.Continue // Codex acts on it first.
		unsupported = common.SuppressOutput && !stops && !muse
	case StopOutput:
		common = output.CommonOutput
		unsupported = output.AdditionalContext != ""
	case PostToolUseFailureOutput:
		common = output.CommonOutput
	case NotificationOutput:
		common = output.CommonOutput
	case SessionEndOutput:
		common = output.CommonOutput
	}
	if unsupported || common.TerminalSequence != "" {
		return fmt.Errorf("unsupported %s output fields", event)
	}
	return nil
}

func validateClaudeStylePreToolUse(spec profileSpec, output PreToolUseOutput) error {
	if spec.profile.Agent != AgentClaude && output.PermissionDecision == PermissionDecisionDefer {
		return fmt.Errorf("%s PreToolUse output does not support permissionDecision %q", spec.profile.DisplayName, output.PermissionDecision)
	}
	if spec.profile.Agent == AgentCodex {
		// Codex enforces deny and allow+updatedInput on PreToolUse, but rejects
		// ask, defer, continue=false, updatedInput with deny, and
		// permissionDecisionReason without an emitted permissionDecision:
		// https://github.com/openai/codex/blob/main/codex-rs/hooks/src/engine/output_parser.rs
		if output.PermissionDecision == PermissionDecisionAsk {
			return fmt.Errorf("%s PreToolUse output does not support permissionDecision %q", spec.profile.DisplayName, output.PermissionDecision)
		}
		if len(output.UpdatedInput) > 0 && output.PermissionDecision == PermissionDecisionDeny {
			return fmt.Errorf("%s PreToolUse output does not support updatedInput with permissionDecision %q", spec.profile.DisplayName, output.PermissionDecision)
		}
		if output.PermissionDecisionReason != "" && output.PermissionDecision != PermissionDecisionDeny && len(output.UpdatedInput) == 0 {
			return fmt.Errorf("%s PreToolUse output requires deny or updatedInput when permissionDecisionReason is set", spec.profile.DisplayName)
		}
		if output.Continue != nil && !*output.Continue {
			return fmt.Errorf("%s PreToolUse output does not support continue=false", spec.profile.DisplayName)
		}
	}
	return nil
}

func validateClaudeStyleDecision(spec profileSpec, event Event, decision Decision) error {
	if decision == "" || decision == DecisionBlock || spec.profile.Agent == AgentQwen {
		return nil
	}
	// Claude, Codex, and Factory Droid use block for these Claude-shaped
	// lifecycle controls. Qwen uses the same envelope but explicitly accepts
	// allow, deny, and block, so its profile retains the broader vocabulary:
	// https://code.claude.com/docs/en/hooks#stop-decision-control
	// https://developers.openai.com/codex/config-advanced#hooks
	// https://docs.factory.ai/docs/harness/hooks#posttooluse-prompt-and-stop-control
	// https://github.com/QwenLM/qwen-code/blob/main/docs/users/features/hooks.md#userpromptsubmit
	return fmt.Errorf(
		"%s %s output does not support decision %q",
		spec.profile.DisplayName, event, decision,
	)
}

// encodeCopilotResponse writes Copilot CLI's own fields. Its reference leaves out
// the prompt answers, the context of PreToolUse, and the block of a tool result,
// which 1.0.129 all honors.
func encodeCopilotResponse(event Event, value any) (map[string]any, error) {
	response := map[string]any{}
	switch output := value.(type) {
	case SessionStartOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.InitialUserMessage != "" || output.SessionTitle != "" ||
			len(output.WatchPaths) > 0 || output.ReloadSkills {
			return nil, errors.New("unsupported SessionStart output fields")
		}
		addValue(response, "additionalContext", output.AdditionalContext)
	case UserPromptSubmitOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.SessionTitle != "" || output.SuppressOriginalPrompt {
			return nil, errors.New("unsupported UserPromptSubmit output fields")
		}
		if err := addCopilotBlock(response, event, output.Decision, output.Reason); err != nil {
			return nil, err
		}
		addValue(response, "additionalContext", output.AdditionalContext)
	case PreToolUseOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.PermissionDecision == PermissionDecisionDefer {
			return nil, errors.New("unsupported PreToolUse output fields")
		}
		addValue(response, "additionalContext", output.AdditionalContext)
		addValue(response, "permissionDecision", output.PermissionDecision)
		addValue(response, "permissionDecisionReason", output.PermissionDecisionReason)
		addRaw(response, "modifiedArgs", output.UpdatedInput)
	case PostToolUseOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if len(output.UpdatedMCPToolOutput) > 0 {
			return nil, errors.New("unsupported PostToolUse output fields")
		}
		if err := addCopilotBlock(response, event, output.Decision, output.Reason); err != nil {
			return nil, err
		}
		addValue(response, "additionalContext", output.AdditionalContext)
		if len(output.UpdatedToolOutput) > 0 {
			result, err := copilotToolResult(output.UpdatedToolOutput)
			if err != nil {
				return nil, err
			}
			response["modifiedResult"] = result
		}
	case PostToolUseFailureOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		addValue(response, "additionalContext", output.AdditionalContext)
	case PermissionRequestOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.Decision != nil {
			if len(output.Decision.UpdatedInput) > 0 || len(output.Decision.UpdatedPermissions) > 0 {
				return nil, errors.New("unsupported PermissionRequest output fields")
			}
			response["behavior"] = output.Decision.Behavior
			addValue(response, "message", output.Decision.Message)
			if output.Decision.Interrupt {
				response["interrupt"] = true
			}
		}
	case StopOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.AdditionalContext != "" {
			return nil, errors.New("unsupported Stop output fields")
		}
		addDecision(response, output.Decision, output.Reason)
	case NotificationOutput:
		if !isZeroOutput(output) {
			return nil, errors.New("unsupported Notification output fields")
		}
	case SessionEndOutput:
		if !isZeroOutput(output) {
			return nil, errors.New("unsupported SessionEnd output fields")
		}
	default:
		return nil, fmt.Errorf("unexpected typed output %T", value)
	}
	return response, nil
}

func addCopilotBlock(response map[string]any, event Event, decision Decision, reason string) error {
	if decision != DecisionBlock && (decision != "" || reason != "") {
		return fmt.Errorf("Copilot %s supports only a block decision", event)
	}
	addDecision(response, decision, reason)
	return nil
}

// copilotToolResult returns output in the only shape that Copilot applies. It
// keeps the original tool output, without an error, for any other shape:
// https://docs.github.com/en/copilot/reference/hooks-reference
func copilotToolResult(output json.RawMessage) (any, error) {
	var value any
	if err := json.Unmarshal(output, &value); err != nil {
		return nil, fmt.Errorf("updatedToolOutput: %w", err)
	}
	switch value := value.(type) {
	case string:
		return map[string]string{"resultType": "success", "textResultForLlm": value}, nil
	case map[string]any:
		_, hasText := value["textResultForLlm"].(string)
		if resultType := value["resultType"]; hasText && (resultType == "success" || resultType == "failure") {
			return output, nil
		}
	}
	return nil, errors.New(`updatedToolOutput must be a string or an object with textResultForLlm and a resultType of "success" or "failure"`)
}

// encodeCursorResponse follows Cursor's native hook schemas:
// https://cursor.com/docs/hooks.md#hook-events
// They leave out additional_context for preToolUse and beforeSubmitPrompt, which
// CLI 2026.12.23 honors.
func encodeCursorResponse(event Event, value any) (map[string]any, error) {
	response := map[string]any{}
	if isZeroOutput(value) {
		return response, nil
	}
	switch output := value.(type) {
	case SessionStartOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.InitialUserMessage != "" || output.SessionTitle != "" ||
			len(output.WatchPaths) > 0 || output.ReloadSkills {
			return nil, errors.New("unsupported SessionStart output fields")
		}
		addValue(response, "additional_context", output.AdditionalContext)
	case UserPromptSubmitOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.SessionTitle != "" || output.SuppressOriginalPrompt {
			return nil, errors.New("unsupported UserPromptSubmit output fields")
		}
		addValue(response, "additional_context", output.AdditionalContext)
		switch output.Decision {
		case DecisionBlock:
			response["continue"] = false
			response["user_message"] = output.Reason
		case "":
			if output.Reason != "" {
				return nil, errors.New("UserPromptSubmit reason requires a block decision")
			}
		default:
			return nil, fmt.Errorf(
				"Cursor UserPromptSubmit does not support decision %q", output.Decision,
			)
		}
	case PreToolUseOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		addValue(response, "additional_context", output.AdditionalContext)
		switch output.PermissionDecision {
		case PermissionDecisionAllow:
			response["permission"] = "allow"
		case PermissionDecisionDeny:
			response["permission"] = "deny"
			response["user_message"] = output.PermissionDecisionReason
			response["agent_message"] = output.PermissionDecisionReason
		case "":
		default:
			return nil, fmt.Errorf(
				"Cursor PreToolUse does not support permission decision %q",
				output.PermissionDecision,
			)
		}
		if output.PermissionDecisionReason != "" &&
			output.PermissionDecision != PermissionDecisionDeny {
			return nil, errors.New("PreToolUse reason requires a deny decision")
		}
		addRaw(response, "updated_input", output.UpdatedInput)
	case PostToolUseOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.Decision != "" || output.Reason != "" || len(output.UpdatedToolOutput) > 0 || len(output.UpdatedMCPToolOutput) > 0 {
			return nil, errors.New("unsupported PostToolUse output fields")
		}
		addValue(response, "additional_context", output.AdditionalContext)
	case PostToolUseFailureOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		addValue(response, "additional_context", output.AdditionalContext)
	case StopOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.Decision != DecisionBlock || output.AdditionalContext != "" {
			return nil, errors.New("unsupported Stop output fields")
		}
		response["followup_message"] = output.Reason
	default:
		return nil, fmt.Errorf("Cursor does not support %s control output", event)
	}
	return response, nil
}

// encodeGeminiResponse follows Gemini CLI's native hook response contract.
// BeforeTool decisions are top-level, while input rewrites use
// hookSpecificOutput.tool_input:
// https://github.com/google-gemini/gemini-cli/blob/main/docs/hooks/reference.md#beforetool
// https://github.com/google-gemini/gemini-cli/blob/main/packages/core/src/hooks/types.ts#L327-L347
func encodeGeminiResponse(event Event, value any) (map[string]any, error) {
	response := map[string]any{}
	addSpecific := func(fields map[string]any) {
		if len(fields) == 0 {
			return
		}
		fields["hookEventName"] = geminiEventName(event)
		response["hookSpecificOutput"] = fields
	}

	switch output := value.(type) {
	case SessionStartOutput:
		if err := addGeminiCommonOutput(response, output.CommonOutput); err != nil {
			return nil, err
		}
		// https://github.com/google-gemini/gemini-cli/blob/main/docs/hooks/reference.md#sessionstart
		if output.Continue != nil && !*output.Continue {
			return nil, errors.New("SessionStart does not support continue=false")
		}
		if output.InitialUserMessage != "" || output.SessionTitle != "" ||
			len(output.WatchPaths) > 0 || output.ReloadSkills {
			return nil, errors.New("unsupported SessionStart output fields")
		}
		specific := map[string]any{}
		addValue(specific, "additionalContext", output.AdditionalContext)
		addSpecific(specific)
	case UserPromptSubmitOutput:
		if err := addGeminiCommonOutput(response, output.CommonOutput); err != nil {
			return nil, err
		}
		if output.SessionTitle != "" || output.SuppressOriginalPrompt {
			return nil, errors.New("unsupported UserPromptSubmit output fields")
		}
		addDecision(response, output.Decision, output.Reason)
		specific := map[string]any{}
		addValue(specific, "additionalContext", output.AdditionalContext)
		addSpecific(specific)
	case PreToolUseOutput:
		if err := addGeminiCommonOutput(response, output.CommonOutput); err != nil {
			return nil, err
		}
		if output.PermissionDecision == PermissionDecisionDefer || output.AdditionalContext != "" {
			return nil, errors.New("unsupported PreToolUse output fields")
		}
		addValue(response, "decision", output.PermissionDecision)
		addValue(response, "reason", output.PermissionDecisionReason)
		specific := map[string]any{}
		addRaw(specific, "tool_input", output.UpdatedInput)
		addSpecific(specific)
	case PostToolUseOutput:
		if err := addGeminiCommonOutput(response, output.CommonOutput); err != nil {
			return nil, err
		}
		if len(output.UpdatedToolOutput) > 0 || len(output.UpdatedMCPToolOutput) > 0 {
			return nil, errors.New("unsupported PostToolUse output fields")
		}
		addDecision(response, output.Decision, output.Reason)
		specific := map[string]any{}
		addValue(specific, "additionalContext", output.AdditionalContext)
		addSpecific(specific)
	case NotificationOutput:
		if err := addGeminiCommonOutput(response, output.CommonOutput); err != nil {
			return nil, err
		}
	case StopOutput:
		if err := addGeminiCommonOutput(response, output.CommonOutput); err != nil {
			return nil, err
		}
		if output.AdditionalContext != "" {
			return nil, errors.New("unsupported Stop output fields")
		}
		addDecision(response, output.Decision, output.Reason)
	case SessionEndOutput:
		if err := addGeminiCommonOutput(response, output.CommonOutput); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("Gemini CLI does not support %s output", event)
	}
	return response, nil
}

func addGeminiCommonOutput(response map[string]any, output CommonOutput) error {
	if output.TerminalSequence != "" {
		return errors.New("terminalSequence is unsupported")
	}
	addCommonOutput(response, output)
	return nil
}

// encodeHermesResponse follows Hermes Agent's shell hook wire format:
// https://github.com/NousResearch/hermes-agent/blob/main/agent/shell_hooks/wire.py
func encodeHermesResponse(event Event, value any) (map[string]any, error) {
	response := map[string]any{}
	if isZeroOutput(value) {
		return response, nil
	}
	switch output := value.(type) {
	case UserPromptSubmitOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.SessionTitle != "" || output.SuppressOriginalPrompt {
			return nil, errors.New("unsupported UserPromptSubmit output fields")
		}
		switch output.Decision {
		case DecisionBlock:
			if output.AdditionalContext != "" {
				return nil, errors.New("unsupported UserPromptSubmit output fields")
			}
			response["decision"] = DecisionBlock
			response["reason"] = output.Reason
		case "":
			if output.Reason != "" {
				return nil, errors.New("UserPromptSubmit reason requires a block decision")
			}
			addValue(response, "context", output.AdditionalContext)
		default:
			return nil, fmt.Errorf("Hermes UserPromptSubmit output does not support decision %q", output.Decision)
		}
	case PreToolUseOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.AdditionalContext != "" {
			return nil, errors.New("unsupported PreToolUse output fields")
		}
		switch output.PermissionDecision {
		case PermissionDecisionDeny:
			if len(output.UpdatedInput) > 0 {
				return nil, errors.New("unsupported PreToolUse output fields")
			}
			response["decision"] = DecisionBlock
			response["reason"] = output.PermissionDecisionReason
		case "", PermissionDecisionAllow:
			if len(output.UpdatedInput) == 0 || output.PermissionDecisionReason != "" {
				return nil, errors.New("unsupported PreToolUse output fields")
			}
			response["decision"] = "modify"
			response["tool_input"] = output.UpdatedInput
		default:
			return nil, fmt.Errorf("Hermes PreToolUse output does not support permission decision %q", output.PermissionDecision)
		}
	case StopOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		// Hermes pre_verify follows Claude Stop semantics: block means keep
		// working. It has no native representation for allow or deny:
		// https://hermes-agent.nousresearch.com/docs/user-guide/features/hooks#shell-hooks
		if output.Decision != "" && output.Decision != DecisionBlock {
			return nil, fmt.Errorf(
				"Hermes Stop output does not support decision %q", output.Decision,
			)
		}
		reason := output.Reason
		if reason == "" {
			reason = output.AdditionalContext
		}
		if output.Decision != DecisionBlock && output.AdditionalContext == "" {
			return nil, errors.New("unsupported Stop output fields")
		}
		response["decision"] = DecisionBlock
		response["reason"] = reason
	default:
		return nil, fmt.Errorf("Hermes does not support %s control output", event)
	}
	return response, nil
}

func addCommonOutput(response map[string]any, output CommonOutput) {
	if output.Continue != nil {
		response["continue"] = *output.Continue
	}
	addValue(response, "stopReason", output.StopReason)
	if output.SuppressOutput {
		response["suppressOutput"] = true
	}
	addValue(response, "systemMessage", output.SystemMessage)
	addValue(response, "terminalSequence", output.TerminalSequence)
}

func addDecision(response map[string]any, decision Decision, reason string) {
	addValue(response, "decision", decision)
	addValue(response, "reason", reason)
}

func addValue[T ~string](response map[string]any, key string, value T) bool {
	if value == "" {
		return false
	}
	response[key] = value
	return true
}

func addRaw(response map[string]any, key string, value json.RawMessage) bool {
	if len(value) == 0 {
		return false
	}
	response[key] = value
	return true
}

// matchToolOutput gives replaced output the shape of the tool's own result. In any
// other shape, Claude Code ignores it, so the model reads the original, and Qwen
// Code withholds the output:
// https://code.claude.com/docs/en/hooks#posttooluse-decision-control
// https://github.com/QwenLM/qwen-code/blob/main/docs/users/features/hooks.md#replacing-the-tool-output
func matchToolOutput(agent Agent, tool string, value any) (any, error) {
	output, ok := value.(PostToolUseOutput)
	if !ok || len(output.UpdatedToolOutput) == 0 {
		return value, nil
	}
	text := bytes.HasPrefix(bytes.TrimSpace(output.UpdatedToolOutput), []byte(`"`))
	shaped := map[string]any{}
	switch {
	case agent == AgentQwen && text:
		shaped["llmContent"] = output.UpdatedToolOutput
	case agent == AgentClaude && tool == ToolBash:
		shaped = map[string]any{"stdout": "", "stderr": "", "interrupted": false, "isImage": false}
		if text {
			shaped["stdout"] = output.UpdatedToolOutput
		} else if err := json.Unmarshal(output.UpdatedToolOutput, &shaped); err != nil {
			return nil, fmt.Errorf("updatedToolOutput: %w", err)
		}
	case agent == AgentClaude && text && !strings.HasPrefix(tool, "mcp__"):
		return nil, fmt.Errorf("Claude Code ignores plain text as the output of %s; replace it with an object shaped like tool_response", tool)
	default:
		return value, nil
	}
	var err error
	output.UpdatedToolOutput, err = json.Marshal(shaped)
	return output, err
}

func validateJSONObject(value json.RawMessage) error {
	var object map[string]json.RawMessage
	if err := json.Unmarshal(value, &object); err != nil {
		return err
	}
	if object == nil {
		return errors.New("value is null")
	}
	return nil
}

func requireEmptyCommon(output CommonOutput) error {
	if !isZeroOutput(output) {
		return errors.New("common Claude output fields are unsupported")
	}
	return nil
}

// encodeAgyResponse follows agy's hook output schemas. PreToolUse and Stop
// require a decision, and PreInvocation ends a turn with terminationBehavior:
// https://antigravity.google/docs/hooks/
func encodeAgyResponse(event Event, tool string, toolInput json.RawMessage, value any) (map[string]any, error) {
	response := map[string]any{}
	switch output := value.(type) {
	case SessionStartOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.InitialUserMessage != "" || output.SessionTitle != "" ||
			len(output.WatchPaths) > 0 || output.ReloadSkills {
			return nil, errors.New("unsupported SessionStart output fields")
		}
		if output.AdditionalContext != "" {
			response["injectSteps"] = []any{map[string]any{
				"systemMessage": map[string]any{"systemMessage": output.AdditionalContext},
			}}
		}
	case UserPromptSubmitOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		// PreInvocation runs before every model call, so injected context
		// would repeat within a turn.
		if output.AdditionalContext != "" || output.SessionTitle != "" ||
			output.SuppressOriginalPrompt {
			return nil, errors.New("unsupported UserPromptSubmit output fields")
		}
		switch output.Decision {
		case DecisionBlock:
			response["terminationBehavior"] = "terminate"
			if output.Reason != "" {
				response["injectSteps"] = []any{map[string]any{
					"errorMessage": map[string]any{"userMessage": output.Reason},
				}}
			}
		case "":
			if output.Reason != "" {
				return nil, errors.New("UserPromptSubmit reason requires a block decision")
			}
		default:
			return nil, fmt.Errorf("agy UserPromptSubmit does not support decision %q", output.Decision)
		}
	case PreToolUseOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.AdditionalContext != "" {
			return nil, errors.New("unsupported PreToolUse output fields")
		}
		if len(output.UpdatedInput) > 0 && output.PermissionDecision == PermissionDecisionDeny {
			return nil, errors.New("agy PreToolUse does not support updatedInput with permissionDecision \"deny\"")
		}
		// agy's "allow" defers to its normal permission flow, and
		// "auto_approve" skips it.
		switch output.PermissionDecision {
		case "", PermissionDecisionDefer:
			response["decision"] = "allow"
		case PermissionDecisionAllow:
			response["decision"] = "auto_approve"
		case PermissionDecisionDeny, PermissionDecisionAsk:
			response["decision"] = string(output.PermissionDecision)
		default:
			return nil, fmt.Errorf(
				"agy PreToolUse does not support permission decision %q", output.PermissionDecision,
			)
		}
		addValue(response, "reason", output.PermissionDecisionReason)
		if len(output.UpdatedInput) > 0 {
			overwrite, err := agyOverwriteInput(tool, toolInput, output.UpdatedInput)
			if err != nil {
				return nil, err
			}
			response["overwrite"] = overwrite
		}
	case StopOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.AdditionalContext != "" {
			return nil, errors.New("unsupported Stop output fields")
		}
		// Any decision other than "continue" lets agy stop.
		switch output.Decision {
		case DecisionBlock:
			response["decision"] = "continue"
		case "":
			if output.Reason != "" {
				return nil, errors.New("Stop reason requires a block decision")
			}
			response["decision"] = "allow"
		default:
			return nil, fmt.Errorf("agy Stop does not support decision %q", output.Decision)
		}
		addValue(response, "reason", output.Reason)
	default:
		return nil, fmt.Errorf("agy does not support %s output", event)
	}
	return response, nil
}

func agyOverwriteInput(tool string, origInput, updatedInput json.RawMessage) (json.RawMessage, error) {
	if tool != ToolBash {
		return updatedInput, nil
	}
	var args map[string]json.RawMessage
	if err := json.Unmarshal(updatedInput, &args); err != nil {
		return nil, err
	}
	cmdRaw, hasCmd := args["command"]
	if !hasCmd {
		return updatedInput, nil
	}
	cmdLineRaw, hasCmdLine := args["CommandLine"]
	if !hasCmdLine {
		args["CommandLine"] = cmdRaw
		delete(args, "command")
		return json.Marshal(args)
	}
	if jsonValuesEqual(cmdRaw, cmdLineRaw) {
		delete(args, "command")
		return json.Marshal(args)
	}
	var orig map[string]json.RawMessage
	if len(origInput) > 0 && json.Unmarshal(origInput, &orig) == nil {
		if origCmdLine, ok := orig["CommandLine"]; ok {
			switch {
			case jsonValuesEqual(cmdLineRaw, origCmdLine):
				// Caller cloned normalized ToolInput and edited "command".
				args["CommandLine"] = cmdRaw
				delete(args, "command")
				return json.Marshal(args)
			case jsonValuesEqual(cmdRaw, origCmdLine):
				// Caller cloned normalized ToolInput and edited "CommandLine".
				delete(args, "command")
				return json.Marshal(args)
			}
		}
	}
	return nil, errors.New("agy PreToolUse updatedInput sets conflicting command and CommandLine values")
}

func jsonValuesEqual(a, b json.RawMessage) bool {
	var va, vb any
	if err := json.Unmarshal(a, &va); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &vb); err != nil {
		return false
	}
	return reflect.DeepEqual(va, vb)
}

// OMP's extension result shapes: https://github.com/can1357/oh-my-pi/blob/v19.2.1/packages/coding-agent/src/extensibility/shared-events.ts#L345-L411
func encodeScriptResponse(spec profileSpec, event Event, value any) (map[string]any, error) {
	response := map[string]any{}
	if isZeroOutput(value) {
		return response, nil
	}
	switch output := value.(type) {
	case PreToolUseOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if len(output.UpdatedInput) > 0 || (output.PermissionDecision != "" && output.PermissionDecision != PermissionDecisionDeny) || (output.PermissionDecision == "" && output.PermissionDecisionReason != "") {
			return nil, errors.New("unsupported PreToolUse output fields")
		}
		if output.PermissionDecision == PermissionDecisionDeny {
			response["block"] = true
			addValue(response, "reason", output.PermissionDecisionReason)
		}
		addValue(response, "additionalContext", output.AdditionalContext)
	case PostToolUseOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.Decision != "" || output.Reason != "" || len(output.UpdatedToolOutput) > 0 || len(output.UpdatedMCPToolOutput) > 0 {
			return nil, errors.New("unsupported PostToolUse output fields")
		}
		addValue(response, "additionalContext", output.AdditionalContext)
	case PostToolUseFailureOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		addValue(response, "additionalContext", output.AdditionalContext)
	case StopOutput:
		if err := requireEmptyCommon(output.CommonOutput); err != nil {
			return nil, err
		}
		if output.Decision != DecisionBlock || output.AdditionalContext != "" {
			return nil, errors.New("unsupported Stop output fields")
		}
		response["decision"] = "block"
		addValue(response, "reason", output.Reason)
	default:
		return nil, fmt.Errorf("%s does not support %s control output", spec.profile.DisplayName, event)
	}
	return response, nil
}
