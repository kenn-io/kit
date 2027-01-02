package agenthook

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const maxHookPayloadBytes = 16 << 20

func normalize(agent Agent, input io.Reader) ([]byte, error) {
	spec, ok := profiles[agent]
	if !ok {
		return nil, fmt.Errorf("unsupported agent hook integration %q", agent)
	}

	data, err := io.ReadAll(io.LimitReader(input, maxHookPayloadBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s hook payload: %w", spec.profile.DisplayName, err)
	}
	if len(data) > maxHookPayloadBytes {
		return nil, fmt.Errorf(
			"%s hook payload exceeds %d bytes", spec.profile.DisplayName, maxHookPayloadBytes,
		)
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	var payload map[string]json.RawMessage
	if err := decoder.Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode %s hook payload: %w", spec.profile.DisplayName, err)
	}
	if payload == nil {
		return nil, fmt.Errorf("decode %s hook payload: expected a JSON object", spec.profile.DisplayName)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		return nil, fmt.Errorf("decode %s hook payload: %w", spec.profile.DisplayName, err)
	}

	promoteAliases(payload)
	if agent == AgentCopilot {
		// permissionRequest names its event here:
		// https://docs.github.com/en/copilot/reference/hooks-reference
		promoteFirst(payload, "hook_event_name", payload, "hookName")
	}
	if agent == AgentCursor {
		if err := promoteCursorFields(payload); err != nil {
			return nil, fmt.Errorf("normalize Cursor hook payload: %w", err)
		}
	}
	if agent == AgentAgy {
		if err := promoteAgyFields(payload); err != nil {
			return nil, fmt.Errorf("normalize Antigravity CLI hook payload: %w", err)
		}
	}
	if agent == AgentHermes {
		if err := promoteHermesExtra(payload); err != nil {
			return nil, fmt.Errorf("normalize Hermes Agent hook payload: %w", err)
		}
	}
	if agent == AgentGemini {
		// https://github.com/google-gemini/gemini-cli/blob/main/packages/core/src/hooks/types.ts#L564
		for field, values := range map[string][2]string{
			"notification_type": {"ToolPermission", string(NotificationPermissionPrompt)},
			"reason":            {"exit", string(SessionEndPromptInputExit)},
		} {
			if err := normalizePayloadString(payload, field, func(value string) string {
				if value == values[0] {
					return values[1]
				}
				return value
			}); err != nil {
				return nil, fmt.Errorf("normalize Gemini CLI hook payload: %w", err)
			}
		}
	}
	if agent == AgentPi {
		if err := promotePiReason(payload); err != nil {
			return nil, fmt.Errorf("normalize Pi hook payload: %w", err)
		}
	}
	if err := normalizePayloadString(payload, "hook_event_name", func(value string) string {
		if agent == AgentCopilot && value == "permissionRequest" {
			return string(EventPermissionRequest)
		}
		return canonicalEventName(spec, value)
	}); err != nil {
		return nil, fmt.Errorf("normalize %s hook payload: %w", spec.profile.DisplayName, err)
	}
	if err := normalizePayloadString(payload, "tool_name", func(value string) string {
		if value == spec.shellToolName || (agent == AgentCopilot && isCopilotShellTool(value)) {
			return ToolBash
		}
		return value
	}); err != nil {
		return nil, fmt.Errorf("normalize %s hook payload: %w", spec.profile.DisplayName, err)
	}
	if agent == AgentAgy {
		if err := promoteAgyBashCommand(payload); err != nil {
			return nil, fmt.Errorf("normalize Antigravity CLI hook payload: %w", err)
		}
	}

	data, err = json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode normalized %s hook payload: %w", spec.profile.DisplayName, err)
	}
	return append(data, '\n'), nil
}

func promoteAliases(payload map[string]json.RawMessage) {
	aliases := []struct {
		canonical string
		native    []string
	}{
		{canonical: "session_id", native: []string{"conversation_id", "sessionId", "sessionID"}},
		{canonical: "transcript_path", native: []string{"transcriptPath"}},
		{canonical: "hook_event_name", native: []string{"hookEventName"}},
		{canonical: "turn_id", native: []string{"turnId", "turnID"}},
		{canonical: "stop_hook_active", native: []string{"stopHookActive"}},
		{canonical: "last_assistant_message", native: []string{"prompt_response", "lastAssistantMessage"}},
		{canonical: "tool_name", native: []string{"toolName"}},
		{canonical: "tool_use_id", native: []string{"tool_call_id", "toolUseId", "toolUseID", "toolCallId", "toolCallID"}},
		{canonical: "tool_input", native: []string{"toolInput"}},
		{canonical: "tool_response", native: []string{"tool_result", "tool_output", "toolResponse", "toolOutput"}},
		{canonical: "notification_type", native: []string{"notificationType"}},
	}
	for _, alias := range aliases {
		promoteFirst(payload, alias.canonical, payload, alias.native...)
	}
}

// promoteCursorFields maps Cursor's own fields:
// https://cursor.com/docs/hooks.md#common-schema
func promoteCursorFields(payload map[string]json.RawMessage) error {
	promoteFirst(payload, "error", payload, "error_message")
	var fields struct {
		CWD            string   `json:"cwd"`
		WorkspaceRoots []string `json:"workspace_roots"`
		LoopCount      int      `json:"loop_count"`
		Duration       *float64 `json:"duration"`
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	set := func(name string, value any) {
		if err == nil {
			payload[name], err = json.Marshal(value)
		}
	}
	if fields.CWD == "" && len(fields.WorkspaceRoots) > 0 {
		set("cwd", fields.WorkspaceRoots[0])
	}
	if fields.LoopCount > 0 {
		set("stop_hook_active", true)
	}
	if _, exists := payload["duration_ms"]; !exists && fields.Duration != nil {
		set("duration_ms", int64(*fields.Duration)) // Cursor sends fractions of a millisecond.
	}
	return err
}

// promoteAgyFields maps agy's camelCase fields and nested toolCall:
// https://antigravity.google/docs/hooks/
func promoteAgyFields(payload map[string]json.RawMessage) error {
	promoteFirst(payload, "session_id", payload, "conversationId")
	promoteFirst(payload, "model", payload, "modelName")
	promoteFirst(payload, "prompt", payload, "lastUserInput")
	// agy 1.5 sends continuationActive on Stop once a Stop hook has asked it
	// to continue. The hooks reference does not list it yet.
	promoteFirst(payload, "stop_hook_active", payload, "continuationActive")
	if _, exists := payload["agent_id"]; !exists {
		conversationID, err := optionalStringField(payload, "conversationId")
		if err != nil {
			return err
		}
		rootConversationID, err := optionalStringField(payload, "rootConversationId")
		if err != nil {
			return err
		}
		if conversationID != "" && rootConversationID != "" && conversationID != rootConversationID {
			encoded, err := json.Marshal(conversationID)
			if err != nil {
				return err
			}
			payload["agent_id"] = encoded
		}
	}
	raw, ok := payload["toolCall"]
	if !ok {
		return nil
	}
	var call map[string]json.RawMessage
	if err := json.Unmarshal(raw, &call); err != nil {
		return fmt.Errorf("field %q must be an object: %w", "toolCall", err)
	}
	promoteFirst(payload, "tool_name", call, "name")
	promoteFirst(payload, "tool_input", call, "args")
	promoteFirst(payload, "tool_use_id", call, "id")
	return nil
}

// promoteAgyBashCommand copies Antigravity CLI's CommandLine to command so
// Claude-style Bash hooks see the command while keeping the original fields.
func promoteAgyBashCommand(payload map[string]json.RawMessage) error {
	toolName, err := optionalStringField(payload, "tool_name")
	if err != nil || toolName != ToolBash {
		return err
	}
	raw, ok := payload["tool_input"]
	if !ok {
		return nil
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(raw, &args) == nil && args != nil {
		cmdLine, hasCmdLine := args["CommandLine"]
		if !hasCmdLine {
			return nil
		}
		// Always mirror CommandLine into command so a model-supplied command
		// argument cannot hide the command Antigravity actually executes.
		// Original arguments stay intact in CommonInput.Raw under toolCall.
		args["command"] = cmdLine
		encoded, err := json.Marshal(args)
		if err != nil {
			return err
		}
		payload["tool_input"] = encoded
	}
	return nil
}

func promoteHermesExtra(payload map[string]json.RawMessage) error {
	raw, ok := payload["extra"]
	if !ok {
		return nil
	}
	var extra map[string]json.RawMessage
	if err := json.Unmarshal(raw, &extra); err != nil {
		return fmt.Errorf("field %q must be an object: %w", "extra", err)
	}
	promoteFirst(payload, "prompt", extra, "user_message")
	promoteFirst(payload, "turn_id", extra, "turn_id")
	promoteFirst(payload, "tool_use_id", extra, "tool_call_id")
	promoteFirst(payload, "tool_response", extra, "result")
	if _, exists := payload["agent_id"]; !exists {
		// Hermes subagents run with platform="subagent":
		// https://github.com/NousResearch/hermes-agent/blob/main/agent/subagents/spawn.py
		platform, err := optionalStringField(extra, "platform")
		if err != nil {
			return err
		}
		if platform == "subagent" {
			sessionID, err := optionalStringField(payload, "session_id")
			if err != nil {
				return err
			}
			if sessionID != "" {
				encoded, err := json.Marshal(sessionID)
				if err != nil {
					return err
				}
				payload["agent_id"] = encoded
			}
		}
	}
	return nil
}

func optionalStringField(fields map[string]json.RawMessage, key string) (string, error) {
	raw, ok := fields[key]
	if !ok {
		return "", nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("field %q must be a string: %w", key, err)
	}
	return value, nil
}

func promoteFirst(
	payload map[string]json.RawMessage,
	canonical string,
	source map[string]json.RawMessage,
	aliases ...string,
) {
	if _, exists := payload[canonical]; exists {
		return
	}
	for _, alias := range aliases {
		if value, exists := source[alias]; exists {
			payload[canonical] = value
			return
		}
	}
}

func normalizePayloadString(
	payload map[string]json.RawMessage,
	field string,
	normalize func(string) string,
) error {
	raw, ok := payload[field]
	if !ok {
		return nil
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return fmt.Errorf("field %q must be a string: %w", field, err)
	}
	value = normalize(value)
	encoded, err := json.Marshal(value)
	if err != nil {
		return err
	}
	payload[field] = encoded
	return nil
}

func canonicalEventName(spec profileSpec, native string) string {
	for _, event := range spec.profile.SupportedEvents {
		if native == string(event) || native == nativeEventName(spec, event) {
			return string(event)
		}
	}
	return native
}
