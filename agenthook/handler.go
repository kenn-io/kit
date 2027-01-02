package agenthook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

// Handler receives normalized hook events. Embed NoopHandler
// and override only the event methods an application needs.
type Handler interface {
	SessionStart(context.Context, SessionStartInput) (SessionStartOutput, error)
	UserPromptSubmit(context.Context, UserPromptSubmitInput) (UserPromptSubmitOutput, error)
	PreToolUse(context.Context, PreToolUseInput) (PreToolUseOutput, error)
	PostToolUse(context.Context, PostToolUseInput) (PostToolUseOutput, error)
	PostToolUseFailure(context.Context, PostToolUseFailureInput) (PostToolUseFailureOutput, error)
	PermissionRequest(context.Context, PermissionRequestInput) (PermissionRequestOutput, error)
	Notification(context.Context, NotificationInput) (NotificationOutput, error)
	Interrupt(context.Context, InterruptInput) (InterruptOutput, error)
	Stop(context.Context, StopInput) (StopOutput, error)
	SessionEnd(context.Context, SessionEndInput) (SessionEndOutput, error)
}

// NoopHandler implements Handler without taking any action. Applications can
// embed it and override only the event methods they handle.
type NoopHandler struct{}

func (NoopHandler) SessionStart(context.Context, SessionStartInput) (SessionStartOutput, error) {
	return SessionStartOutput{}, nil
}

func (NoopHandler) UserPromptSubmit(
	context.Context,
	UserPromptSubmitInput,
) (UserPromptSubmitOutput, error) {
	return UserPromptSubmitOutput{}, nil
}

func (NoopHandler) PreToolUse(context.Context, PreToolUseInput) (PreToolUseOutput, error) {
	return PreToolUseOutput{}, nil
}

func (NoopHandler) PostToolUse(context.Context, PostToolUseInput) (PostToolUseOutput, error) {
	return PostToolUseOutput{}, nil
}

func (NoopHandler) PostToolUseFailure(
	context.Context,
	PostToolUseFailureInput,
) (PostToolUseFailureOutput, error) {
	return PostToolUseFailureOutput{}, nil
}

func (NoopHandler) PermissionRequest(
	context.Context,
	PermissionRequestInput,
) (PermissionRequestOutput, error) {
	return PermissionRequestOutput{}, nil
}

func (NoopHandler) Notification(
	context.Context,
	NotificationInput,
) (NotificationOutput, error) {
	return NotificationOutput{}, nil
}

func (NoopHandler) Interrupt(context.Context, InterruptInput) (InterruptOutput, error) {
	return InterruptOutput{}, nil
}

func (NoopHandler) Stop(context.Context, StopInput) (StopOutput, error) {
	return StopOutput{}, nil
}

func (NoopHandler) SessionEnd(context.Context, SessionEndInput) (SessionEndOutput, error) {
	return SessionEndOutput{}, nil
}

// Handle normalizes one native agent payload, dispatches its event to
// handler, and writes an agent-compatible hook response as JSON. Input must be
// one finite JSON object that reaches EOF; payloads larger than 16 MiB are
// rejected. Context cancellation governs handler execution, but cannot
// interrupt reads from an arbitrary io.Reader.
func Handle(
	ctx context.Context,
	agent Agent,
	input io.Reader,
	output io.Writer,
	handler Handler,
) error {
	if handler == nil {
		return errors.New("agent hook handler is required")
	}
	if output == nil {
		return errors.New("agent hook output writer is required")
	}
	spec, ok := profiles[agent]
	if !ok {
		return fmt.Errorf("unsupported agent hook integration %q", agent)
	}
	payload, err := normalize(agent, input)
	if err != nil {
		return err
	}

	var envelope struct {
		HookEventName Event  `json:"hook_event_name"`
		CursorVersion string `json:"cursor_version"`
	}
	if err := json.Unmarshal(payload, &envelope); err != nil {
		return fmt.Errorf("decode normalized agent hook payload: %w", err)
	}
	if envelope.HookEventName == "" {
		return errors.New("normalized agent hook payload missing hook_event_name")
	}

	if agent == AgentClaude && envelope.CursorVersion != "" {
		// Cursor also runs Claude Code's hooks. Leave its events to the hook
		// installed for Cursor, so none is reported twice or as Claude Code's:
		// https://cursor.com/docs/reference/third-party-hooks.md
		_, err := io.WriteString(output, "{}\n")
		return err
	}

	if agent == AgentHermes && envelope.HookEventName == hermesFormerSessionEndEvent {
		// An entry from an earlier kit version still runs after every answer
		// until the application installs its hooks again.
		_, err := io.WriteString(output, "{}\n")
		return err
	}

	result, err := dispatch(ctx, handler, spec, envelope.HookEventName, payload)
	if err != nil {
		return fmt.Errorf("handle %s agent hook: %w", envelope.HookEventName, err)
	}
	response, err := encodeResponse(spec, envelope.HookEventName, result)
	if err != nil {
		return err
	}
	if _, err := output.Write(response); err != nil {
		return fmt.Errorf("encode %s agent hook output: %w", envelope.HookEventName, err)
	}
	return nil
}

type handledOutput struct {
	value     any
	tool      string          // the tool of a PreToolUse or PostToolUse event
	toolInput json.RawMessage // normalized tool_input of a PreToolUse event
}

func dispatch(
	ctx context.Context,
	handler Handler,
	spec profileSpec,
	event Event,
	payload []byte,
) (handledOutput, error) {
	switch event {
	case EventSessionStart:
		var input SessionStartInput
		if err := decodeTypedInput(spec, event, payload, &input.CommonInput, &input); err != nil {
			return handledOutput{}, err
		}
		output, err := handler.SessionStart(ctx, input)
		return handledOutput{value: output}, err
	case EventUserPromptSubmit:
		var input UserPromptSubmitInput
		if err := decodeTypedInput(spec, event, payload, &input.CommonInput, &input); err != nil {
			return handledOutput{}, err
		}
		output, err := handler.UserPromptSubmit(ctx, input)
		return handledOutput{value: output}, err
	case EventPreToolUse:
		var input PreToolUseInput
		if err := decodeTypedInput(spec, event, payload, &input.CommonInput, &input); err != nil {
			return handledOutput{}, err
		}
		output, err := handler.PreToolUse(ctx, input)
		return handledOutput{value: output, tool: input.ToolName, toolInput: input.ToolInput}, err
	case EventPostToolUse:
		var input PostToolUseInput
		if err := decodeTypedInput(spec, event, payload, &input.CommonInput, &input); err != nil {
			return handledOutput{}, err
		}
		output, err := handler.PostToolUse(ctx, input)
		return handledOutput{value: output, tool: input.ToolName}, err
	case EventPostToolUseFailure:
		var input PostToolUseFailureInput
		if err := decodeTypedInput(spec, event, payload, &input.CommonInput, &input); err != nil {
			return handledOutput{}, err
		}
		output, err := handler.PostToolUseFailure(ctx, input)
		return handledOutput{value: output}, err
	case EventPermissionRequest:
		var input PermissionRequestInput
		if err := decodeTypedInput(spec, event, payload, &input.CommonInput, &input); err != nil {
			return handledOutput{}, err
		}
		output, err := handler.PermissionRequest(ctx, input)
		return handledOutput{value: output}, err
	case EventNotification:
		var input NotificationInput
		if err := decodeTypedInput(spec, event, payload, &input.CommonInput, &input); err != nil {
			return handledOutput{}, err
		}
		output, err := handler.Notification(ctx, input)
		return handledOutput{value: output}, err
	case EventInterrupt:
		var input InterruptInput
		if err := decodeTypedInput(spec, event, payload, &input.CommonInput, &input); err != nil {
			return handledOutput{}, err
		}
		output, err := handler.Interrupt(ctx, input)
		return handledOutput{value: output}, err
	case EventStop:
		var input StopInput
		if err := decodeTypedInput(spec, event, payload, &input.CommonInput, &input); err != nil {
			return handledOutput{}, err
		}
		output, err := handler.Stop(ctx, input)
		return handledOutput{value: output}, err
	case EventSessionEnd:
		var input SessionEndInput
		if err := decodeTypedInput(spec, event, payload, &input.CommonInput, &input); err != nil {
			return handledOutput{}, err
		}
		output, err := handler.SessionEnd(ctx, input)
		return handledOutput{value: output}, err
	default:
		return handledOutput{}, fmt.Errorf("unsupported Claude hook event %q", event)
	}
}

func decodeTypedInput(
	spec profileSpec,
	event Event,
	payload []byte,
	common *CommonInput,
	target any,
) error {
	if err := json.Unmarshal(payload, target); err != nil {
		return fmt.Errorf("decode typed agent hook input: %w", err)
	}
	common.Raw = append(common.Raw[:0], payload...)
	if common.SessionID == "" {
		return fmt.Errorf("%s input missing session_id", event)
	}
	return validateTypedInput(spec, event, target)
}

func validateTypedInput(spec profileSpec, event Event, input any) error {
	missingToolInput := func(name string, toolInput json.RawMessage) error {
		if name == "" {
			return fmt.Errorf("%s input missing tool_name", event)
		}
		if len(toolInput) == 0 || string(toolInput) == "null" {
			return fmt.Errorf("%s input missing tool_input", event)
		}
		return nil
	}
	switch value := input.(type) {
	case *SessionStartInput:
		return validateInputRequirement(
			spec, event, "source", spec.sessionSourceRequirement, value.Source == "",
		)
	case *UserPromptSubmitInput:
		return validateInputRequirement(spec, event, "prompt", spec.userPromptRequirement, value.Prompt == "")
	case *PreToolUseInput:
		return missingToolInput(value.ToolName, value.ToolInput)
	case *PostToolUseInput:
		if err := missingToolInput(value.ToolName, value.ToolInput); err != nil {
			return err
		}
		if len(value.ToolResponse) == 0 || string(value.ToolResponse) == "null" {
			return errors.New("PostToolUse input missing tool_response")
		}
	case *PostToolUseFailureInput:
		if err := missingToolInput(value.ToolName, value.ToolInput); err != nil {
			return err
		}
		if value.Error == "" {
			return errors.New("PostToolUseFailure input missing error")
		}
	case *PermissionRequestInput:
		return missingToolInput(value.ToolName, value.ToolInput)
	case *NotificationInput:
		if value.Message == "" {
			return errors.New("Notification input missing message")
		}
		if value.NotificationType == "" {
			return errors.New("Notification input missing notification_type")
		}
	case *SessionEndInput:
		return validateInputRequirement(
			spec, event, "reason", spec.sessionEndReasonRequirement, value.Reason == "",
		)
	}
	return nil
}

func validateInputRequirement(
	spec profileSpec,
	event Event,
	field string,
	requirement inputRequirement,
	missing bool,
) error {
	switch requirement {
	case inputOptional:
		return nil
	case inputRequired:
		if missing {
			return fmt.Errorf("%s input missing %s", event, field)
		}
		return nil
	default:
		return fmt.Errorf(
			"%s has no %s %s requirement",
			spec.profile.DisplayName, event, field,
		)
	}
}

func encodeResponse(spec profileSpec, event Event, output handledOutput) ([]byte, error) {
	if err := validateTypedOutput(event, output.value); err != nil {
		return nil, fmt.Errorf("encode %s %s output: %w", spec.profile.DisplayName, event, err)
	}
	encode := func(value any) (map[string]any, error) {
		value, err := matchToolOutput(spec.profile.Agent, output.tool, value)
		if err != nil {
			return nil, err
		}
		return encodeAgentResponse(spec, event, output.tool, output.toolInput, value)
	}
	value := withDefaultReason(output.value)
	response, err := encode(value)
	if err != nil {
		// Several agents go ahead after a failed hook, so a field that this agent
		// lacks must not cost a block, nor a request to stop that it supports.
		for _, essential := range essentialOutput(value) {
			if isZeroOutput(essential) {
				continue
			}
			if reduced, reducedErr := encode(essential); reducedErr == nil {
				response, err = reduced, nil
				break
			}
		}
	}
	if err != nil {
		return nil, fmt.Errorf("encode %s %s output: %w", spec.profile.DisplayName, event, err)
	}
	data, err := json.Marshal(response)
	if err != nil {
		return nil, fmt.Errorf("encode %s agent hook output: %w", event, err)
	}
	return append(data, '\n'), nil
}

func encodeAgentResponse(spec profileSpec, event Event, tool string, toolInput json.RawMessage, value any) (map[string]any, error) {
	switch spec.responseFormat {
	case responseAgy:
		return encodeAgyResponse(event, tool, toolInput, value)
	case responseClaude:
		return encodeClaudeResponse(spec, event, value)
	case responseCopilot:
		return encodeCopilotResponse(event, value)
	case responseCursor:
		return encodeCursorResponse(event, value)
	case responseGemini:
		return encodeGeminiResponse(event, value)
	case responseHermes:
		return encodeHermesResponse(event, value)
	case responseScript:
		return encodeScriptResponse(spec, event, value)
	case responseObservational:
		if !isZeroOutput(value) {
			return nil, errors.New("control output is unsupported")
		}
		return map[string]any{}, nil
	default:
		return nil, errors.New("unsupported agent hook response format")
	}
}

func isBlock(decision Decision) bool { return decision == DecisionBlock || decision == DecisionDeny }

// withDefaultReason fills in a missing reason. Some agents refuse a block without
// one, and go ahead.
func withDefaultReason(value any) any {
	reason := func(blocked bool, given string) string {
		if blocked && strings.TrimSpace(given) == "" {
			return "Blocked by hook"
		}
		return given
	}
	switch output := value.(type) {
	case UserPromptSubmitOutput:
		output.Reason = reason(isBlock(output.Decision), output.Reason)
		return output
	case PreToolUseOutput:
		output.PermissionDecisionReason = reason(output.PermissionDecision == PermissionDecisionDeny, output.PermissionDecisionReason)
		return output
	case PostToolUseOutput:
		output.Reason = reason(isBlock(output.Decision), output.Reason)
		return output
	case StopOutput:
		output.Reason = reason(isBlock(output.Decision), output.Reason)
		return output
	}
	return value
}

// essentialOutput returns value reduced to its block, its replaced tool output, and
// its request to end the whole run, and then the same without that request. Only an
// answer that ends the run goes without its replaced tool output: otherwise the
// agent could read what the handler meant to hide. A result that is empty holds
// nothing essential.
func essentialOutput(value any) []any {
	stop := func(output CommonOutput) CommonOutput {
		if output.Continue == nil || *output.Continue {
			return CommonOutput{}
		}
		return CommonOutput{Continue: output.Continue, StopReason: output.StopReason}
	}
	switch output := value.(type) {
	case SessionStartOutput:
		return []any{SessionStartOutput{CommonOutput: stop(output.CommonOutput)}}
	case UserPromptSubmitOutput:
		var kept UserPromptSubmitOutput
		if isBlock(output.Decision) {
			kept.Decision, kept.Reason = output.Decision, output.Reason
		}
		stopping := kept
		stopping.CommonOutput = stop(output.CommonOutput)
		return []any{stopping, kept}
	case PreToolUseOutput:
		var kept PreToolUseOutput
		switch {
		case output.PermissionDecision == PermissionDecisionDeny:
			kept.PermissionDecision, kept.PermissionDecisionReason = output.PermissionDecision, output.PermissionDecisionReason
		case len(output.UpdatedInput) > 0 && (output.PermissionDecision == "" || output.PermissionDecision == PermissionDecisionAllow):
			kept.PermissionDecision, kept.UpdatedInput = output.PermissionDecision, output.UpdatedInput
		}
		stopping := kept
		stopping.CommonOutput = stop(output.CommonOutput)
		return []any{stopping, kept}
	case PermissionRequestOutput:
		if output.Decision != nil && output.Decision.Behavior == PermissionBehaviorDeny {
			block := PermissionRequestDecision{Behavior: PermissionBehaviorDeny, Message: output.Decision.Message}
			interrupting := block
			interrupting.Interrupt = output.Decision.Interrupt
			return []any{
				PermissionRequestOutput{CommonOutput: stop(output.CommonOutput), Decision: &interrupting},
				PermissionRequestOutput{Decision: &interrupting},
				PermissionRequestOutput{Decision: &block},
			}
		}
	case PostToolUseOutput:
		kept := PostToolUseOutput{UpdatedToolOutput: output.UpdatedToolOutput, UpdatedMCPToolOutput: output.UpdatedMCPToolOutput}
		if isBlock(output.Decision) {
			kept.Decision, kept.Reason = output.Decision, output.Reason
		}
		stopping := kept
		stopping.CommonOutput = stop(output.CommonOutput)
		if stopping.Continue == nil {
			return []any{kept}
		}
		stopOnly := stopping
		stopOnly.UpdatedToolOutput, stopOnly.UpdatedMCPToolOutput = nil, nil
		return []any{stopping, stopOnly, kept}
	case PostToolUseFailureOutput:
		return []any{PostToolUseFailureOutput{CommonOutput: stop(output.CommonOutput)}}
	case StopOutput:
		// A block keeps the agent working, so never drop a request to end the run.
		kept := StopOutput{CommonOutput: stop(output.CommonOutput)}
		if isBlock(output.Decision) {
			kept.Decision, kept.Reason = output.Decision, output.Reason
		}
		return []any{kept}
	}
	return nil
}

func validateTypedOutput(event Event, value any) error {
	switch output := value.(type) {
	case UserPromptSubmitOutput:
		return validateDecision(event, output.Decision)
	case PreToolUseOutput:
		switch output.PermissionDecision {
		case "", PermissionDecisionAllow, PermissionDecisionDeny,
			PermissionDecisionAsk, PermissionDecisionDefer:
		default:
			return fmt.Errorf(
				"%s output has invalid permission decision %q",
				event, output.PermissionDecision,
			)
		}
		if len(output.UpdatedInput) > 0 {
			if err := validateJSONObject(output.UpdatedInput); err != nil {
				return fmt.Errorf("PreToolUse updatedInput must be a JSON object: %w", err)
			}
		}
	case PostToolUseOutput:
		return validateDecision(event, output.Decision)
	case PermissionRequestOutput:
		if output.Decision == nil {
			return nil
		}
		switch output.Decision.Behavior {
		case PermissionBehaviorAllow, PermissionBehaviorDeny:
		default:
			return fmt.Errorf(
				"%s output has invalid behavior %q", event, output.Decision.Behavior,
			)
		}
		if len(output.Decision.UpdatedInput) > 0 {
			if err := validateJSONObject(output.Decision.UpdatedInput); err != nil {
				return fmt.Errorf(
					"PermissionRequest updatedInput must be a JSON object: %w", err,
				)
			}
		}
	case StopOutput:
		return validateDecision(event, output.Decision)
	}
	return nil
}

func validateDecision(event Event, decision Decision) error {
	switch decision {
	case "", DecisionAllow, DecisionDeny, DecisionBlock:
	default:
		return fmt.Errorf("%s output has invalid decision %q", event, decision)
	}
	return nil
}

func isZeroOutput(output any) bool {
	return reflect.ValueOf(output).IsZero()
}
