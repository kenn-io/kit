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
	value any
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
		return handledOutput{value: output}, err
	case EventPostToolUse:
		var input PostToolUseInput
		if err := decodeTypedInput(spec, event, payload, &input.CommonInput, &input); err != nil {
			return handledOutput{}, err
		}
		output, err := handler.PostToolUse(ctx, input)
		return handledOutput{value: output}, err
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
	response, err := encodeAgentResponse(spec, event, output.value)
	if err != nil {
		// Several agents go ahead after a failed hook, so a field that this agent
		// lacks must not cost a block, nor a request to stop that it supports.
		for _, block := range blockOnly(output.value) {
			if reduced, reducedErr := encodeAgentResponse(spec, event, block); reducedErr == nil {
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

func encodeAgentResponse(spec profileSpec, event Event, value any) (map[string]any, error) {
	switch spec.responseFormat {
	case responseAgy:
		return encodeAgyResponse(event, value)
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

// blockOnly returns value reduced to its block, first with and then without its
// requests to end the whole run. It returns nothing when value does not stop a
// prompt or a tool. A replaced tool output is no extra: without it, the agent
// could read what the handler meant to hide.
func blockOnly(value any) []any {
	stop := func(output CommonOutput) CommonOutput {
		if output.Continue == nil || *output.Continue {
			return CommonOutput{}
		}
		return CommonOutput{Continue: output.Continue, StopReason: output.StopReason}
	}
	blocks := func(decision Decision) bool { return decision == DecisionBlock || decision == DecisionDeny }
	switch output := value.(type) {
	case UserPromptSubmitOutput:
		if blocks(output.Decision) {
			block := UserPromptSubmitOutput{Decision: output.Decision, Reason: output.Reason}
			stopping := block
			stopping.CommonOutput = stop(output.CommonOutput)
			return []any{stopping, block}
		}
	case PreToolUseOutput:
		if output.PermissionDecision == PermissionDecisionDeny {
			block := PreToolUseOutput{PermissionDecision: output.PermissionDecision, PermissionDecisionReason: output.PermissionDecisionReason}
			stopping := block
			stopping.CommonOutput = stop(output.CommonOutput)
			return []any{stopping, block}
		}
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
		if blocks(output.Decision) && len(output.UpdatedToolOutput) == 0 && len(output.UpdatedMCPToolOutput) == 0 {
			block := PostToolUseOutput{Decision: output.Decision, Reason: output.Reason}
			stopping := block
			stopping.CommonOutput = stop(output.CommonOutput)
			return []any{stopping, block}
		}
	}
	return nil
}

func validateTypedOutput(event Event, value any) error {
	switch output := value.(type) {
	case UserPromptSubmitOutput:
		return validateDecision(event, output.Decision, output.Reason)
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
		if output.PermissionDecision == PermissionDecisionDeny &&
			strings.TrimSpace(output.PermissionDecisionReason) == "" {
			return errors.New("deny output requires a reason")
		}
		if len(output.UpdatedInput) > 0 {
			if err := validateJSONObject(output.UpdatedInput); err != nil {
				return fmt.Errorf("PreToolUse updatedInput must be a JSON object: %w", err)
			}
		}
	case PostToolUseOutput:
		return validateDecision(event, output.Decision, output.Reason)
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
		return validateDecision(event, output.Decision, output.Reason)
	}
	return nil
}

func validateDecision(event Event, decision Decision, reason string) error {
	switch decision {
	case "", DecisionAllow, DecisionDeny, DecisionBlock:
	default:
		return fmt.Errorf("%s output has invalid decision %q", event, decision)
	}
	if decision == DecisionBlock && strings.TrimSpace(reason) == "" {
		return fmt.Errorf("%s block output requires a reason", event)
	}
	return nil
}

func isZeroOutput(output any) bool {
	return reflect.ValueOf(output).IsZero()
}
