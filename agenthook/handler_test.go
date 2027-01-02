package agenthook

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type selectiveHandler struct {
	NoopHandler
	postToolUse *PostToolUseInput
	postOutput  PostToolUseOutput
	interrupt   *InterruptInput
	stop        *StopInput
}

var _ Handler = (*selectiveHandler)(nil)

func (h *selectiveHandler) PostToolUse(
	_ context.Context,
	input PostToolUseInput,
) (PostToolUseOutput, error) {
	h.postToolUse = &input
	return h.postOutput, nil
}

func (h *selectiveHandler) Interrupt(_ context.Context, input InterruptInput) (InterruptOutput, error) {
	h.interrupt = &input
	return InterruptOutput{}, nil
}

func (h *selectiveHandler) Stop(
	_ context.Context,
	input StopInput,
) (StopOutput, error) {
	h.stop = &input
	return StopOutput{Decision: DecisionBlock, Reason: "work remains"}, nil
}

func TestHandleNormalizesAndDispatchesTypedPostToolUse(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	handler := &selectiveHandler{}
	var output bytes.Buffer

	err := Handle(
		t.Context(),
		AgentHermes,
		strings.NewReader(`{
  "session_id":"h1",
  "hook_event_name":"post_tool_call",
  "tool_name":"terminal",
  "tool_input":{"command":"go test ./agenthook"},
  "extra":{"result":"ok","tool_call_id":"call-1","turn_id":"turn-1","status":"ok"}
}`),
		&output,
		handler,
	)

	require.NoError(err)
	require.NotNil(handler.postToolUse)
	input := handler.postToolUse
	assert.Equal("h1", input.SessionID)
	assert.Equal(EventPostToolUse, input.HookEventName)
	assert.Equal(ToolBash, input.ToolName)
	assert.Equal("call-1", input.ToolUseID)
	assert.Equal("turn-1", input.TurnID)
	assert.JSONEq(`"ok"`, string(input.ToolResponse))
	assert.JSONEq(`{"command":"go test ./agenthook"}`, string(input.ToolInput))
	assert.Contains(string(input.Raw), `"extra"`)
	assert.JSONEq(`{}`, output.String())
}

func TestHandleDispatchesMusePostToolUse(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	handler := &selectiveHandler{postOutput: PostToolUseOutput{
		Decision: DecisionBlock, Reason: "output rejected",
	}}
	var output bytes.Buffer

	// Captured from Muse Code 1.4.7.
	err := Handle(
		t.Context(),
		AgentMuse,
		strings.NewReader(`{
  "cwd":"/work",
  "hook_event_name":"PostToolUse",
  "model":"muse-spark-1.2",
  "model_provider":"meta",
  "permission_mode":"bypassPermissions",
  "session_id":"01a13a7d-6d3f-7723-befd-b8d654f1e738",
  "tool_input":{"command":"echo hookprobe","description":"Echo hookprobe text","workdir":"/work"},
  "tool_name":"bash",
  "tool_response":"{\n  \"exit_code\": 0,\n  \"output\": \"hookprobe\\n\"\n}",
  "tool_use_id":"call_01a13a7d86c576e5803275c90658e469",
  "transcript_path":null,
  "turn_id":"9cf6732f-d150-43e5-b962-cb4ca4d72b3b"
}`),
		&output,
		handler,
	)

	require.NoError(err)
	require.NotNil(handler.postToolUse)
	input := handler.postToolUse
	assert.Equal(ToolBash, input.ToolName)
	assert.Equal(PermissionModeBypassPermissions, input.PermissionMode)
	assert.Equal("9cf6732f-d150-43e5-b962-cb4ca4d72b3b", input.TurnID)
	assert.Contains(string(input.Raw), `"model_provider":"meta"`)
	assert.JSONEq(`{"decision":"block","reason":"output rejected"}`, output.String())
}

func TestHandleDispatchesCodexInterrupt(t *testing.T) {
	handler := &selectiveHandler{}
	var output bytes.Buffer
	input := strings.NewReader(`{"session_id":"c1","hook_event_name":"Interrupt","cwd":"/repo","turn_id":"t1"}`)
	require.NoError(t, Handle(t.Context(), AgentCodex, input, &output, handler))
	require.NotNil(t, handler.interrupt)
	assert.Equal(t, EventInterrupt, handler.interrupt.HookEventName)
	assert.Equal(t, "c1", handler.interrupt.SessionID)
	assert.Equal(t, "/repo", handler.interrupt.CWD)
	assert.Equal(t, "t1", handler.interrupt.TurnID)
	assert.JSONEq(t, `{}`, output.String())
}

func TestHandleDispatchesTypedStop(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	handler := &selectiveHandler{}
	var output bytes.Buffer

	err := Handle(
		t.Context(),
		AgentGemini,
		strings.NewReader(`{
  "session_id":"g1",
  "hook_event_name":"AfterAgent",
  "prompt_response":"finished",
  "stop_hook_active":true
}`),
		&output,
		handler,
	)

	require.NoError(err)
	require.NotNil(handler.stop)
	assert.Equal("g1", handler.stop.SessionID)
	assert.Equal(EventStop, handler.stop.HookEventName)
	assert.True(handler.stop.StopHookActive)
	assert.Equal("finished", handler.stop.LastAssistantMessage)
	assert.JSONEq(`{"decision":"block","reason":"work remains"}`, output.String())
}

func TestNoopHandlerImplementsEveryTypedEvent(t *testing.T) {
	var handler Handler = NoopHandler{}
	var output bytes.Buffer

	err := Handle(
		t.Context(),
		AgentClaude,
		strings.NewReader(`{"session_id":"c1","hook_event_name":"Notification","message":"ready","notification_type":"idle_prompt"}`),
		&output,
		handler,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{}`, output.String())
}

func TestHandleRejectsUnknownEventsBeforeCallingHandler(t *testing.T) {
	var output bytes.Buffer

	err := Handle(
		t.Context(),
		AgentClaude,
		strings.NewReader(`{"session_id":"c1","hook_event_name":"FutureEvent"}`),
		&output,
		NoopHandler{},
	)

	require.Error(t, err)
	require.
		ErrorContains(t, err, `unsupported Claude hook event "FutureEvent"`)
	assert.Empty(t, output.String())
}

type preToolHandler struct {
	NoopHandler
	output PreToolUseOutput
}

func (h preToolHandler) PreToolUse(
	context.Context,
	PreToolUseInput,
) (PreToolUseOutput, error) {
	return h.output, nil
}

func TestHandleEncodesTypedClaudePermissionDecision(t *testing.T) {
	var output bytes.Buffer
	handler := preToolHandler{output: PreToolUseOutput{
		PermissionDecision:       PermissionDecisionDeny,
		PermissionDecisionReason: "production command",
		UpdatedInput:             json.RawMessage(`{"command":"true"}`),
	}}

	err := Handle(
		t.Context(),
		AgentClaude,
		strings.NewReader(`{
  "session_id":"c1",
  "hook_event_name":"PreToolUse",
  "tool_name":"Bash",
  "tool_input":{"command":"false"}
}`),
		&output,
		handler,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{
  "hookSpecificOutput": {
    "hookEventName": "PreToolUse",
    "permissionDecision": "deny",
    "permissionDecisionReason": "production command",
    "updatedInput": {"command":"true"}
  }
}`, output.String())
}

func TestHandleEncodesTypedCopilotPermissionDecision(t *testing.T) {
	var output bytes.Buffer
	handler := preToolHandler{output: PreToolUseOutput{
		PermissionDecision:       PermissionDecisionDeny,
		PermissionDecisionReason: "production command",
		UpdatedInput:             json.RawMessage(`{"command":"true"}`),
	}}

	err := Handle(
		t.Context(),
		AgentCopilot,
		strings.NewReader(`{
  "session_id":"c1",
  "hook_event_name":"PreToolUse",
  "tool_name":"Bash",
  "tool_input":{"command":"false"}
}`),
		&output,
		handler,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{
  "permissionDecision": "deny",
  "permissionDecisionReason": "production command",
  "modifiedArgs": {"command":"true"}
	}`, output.String())
}

func TestHandleEncodesGeminiToolDenial(t *testing.T) {
	var output bytes.Buffer
	handler := preToolHandler{output: PreToolUseOutput{
		PermissionDecision:       PermissionDecisionDeny,
		PermissionDecisionReason: "production command",
	}}

	err := Handle(
		t.Context(),
		AgentGemini,
		strings.NewReader(`{
  "session_id":"g1",
  "hook_event_name":"BeforeTool",
  "tool_name":"run_shell_command",
  "tool_input":{"command":"false"}
}`),
		&output,
		handler,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{
  "decision": "deny",
  "reason": "production command"
}`, output.String())
}

func TestHandleEncodesGeminiToolRewrite(t *testing.T) {
	var output bytes.Buffer
	handler := preToolHandler{output: PreToolUseOutput{
		UpdatedInput: json.RawMessage(`{"command":"true"}`),
	}}

	err := Handle(
		t.Context(),
		AgentGemini,
		strings.NewReader(`{
  "session_id":"g1",
  "hook_event_name":"BeforeTool",
  "tool_name":"run_shell_command",
  "tool_input":{"command":"false"}
}`),
		&output,
		handler,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{
  "hookSpecificOutput": {
    "hookEventName": "BeforeTool",
    "tool_input": {"command":"true"}
  }
	}`, output.String())
}

func TestHandleRejectsNonObjectToolRewrite(t *testing.T) {
	tests := []struct {
		name    string
		agent   Agent
		payload string
	}{
		{
			name:  "Claude",
			agent: AgentClaude,
			payload: `{
  "session_id":"c1",
  "hook_event_name":"PreToolUse",
  "tool_name":"Bash",
  "tool_input":{"command":"false"}
}`,
		},
		{
			name:  "Copilot",
			agent: AgentCopilot,
			payload: `{
  "session_id":"c1",
  "hook_event_name":"PreToolUse",
  "tool_name":"Bash",
  "tool_input":{"command":"false"}
}`,
		},
		{
			name:  "Gemini",
			agent: AgentGemini,
			payload: `{
  "session_id":"g1",
  "hook_event_name":"BeforeTool",
  "tool_name":"run_shell_command",
  "tool_input":{"command":"false"}
}`,
		},
		{
			name:  "Qwen",
			agent: AgentQwen,
			payload: `{
  "session_id":"q1",
  "hook_event_name":"PreToolUse",
  "tool_name":"run_shell_command",
  "tool_input":{"command":"false"}
}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			handler := preToolHandler{output: PreToolUseOutput{
				UpdatedInput: json.RawMessage(`[]`),
			}}

			err := Handle(
				t.Context(), tt.agent, strings.NewReader(tt.payload),
				&output, handler,
			)

			require.Error(t, err)
			require.
				ErrorContains(t, err, "PreToolUse updatedInput must be a JSON object")
			assert.Empty(t, output.String())
		})
	}
}

type promptHandler struct {
	NoopHandler
	output UserPromptSubmitOutput
}

type permissionHandler struct {
	NoopHandler
	output PermissionRequestOutput
}

func (h permissionHandler) PermissionRequest(
	context.Context,
	PermissionRequestInput,
) (PermissionRequestOutput, error) {
	return h.output, nil
}

type stopHandler struct {
	NoopHandler
	output StopOutput
}

func (h stopHandler) Stop(context.Context, StopInput) (StopOutput, error) {
	return h.output, nil
}

func (h promptHandler) UserPromptSubmit(
	context.Context,
	UserPromptSubmitInput,
) (UserPromptSubmitOutput, error) {
	return h.output, nil
}

func TestHandleEncodesHermesPromptContext(t *testing.T) {
	var output bytes.Buffer
	handler := promptHandler{output: UserPromptSubmitOutput{
		AdditionalContext: "deployment is production",
	}}

	err := Handle(
		t.Context(),
		AgentHermes,
		strings.NewReader(`{
  "session_id":"h1",
  "hook_event_name":"pre_llm_call",
  "extra":{"user_message":"deploy"}
}`),
		&output,
		handler,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{"context":"deployment is production"}`, output.String())
}

func TestHandleRejectsHermesStopContextWithExplicitAllow(t *testing.T) {
	var output bytes.Buffer
	handler := stopHandler{output: StopOutput{
		Decision:          DecisionAllow,
		AdditionalContext: "continue checking the deployment",
	}}

	err := Handle(
		t.Context(),
		AgentHermes,
		strings.NewReader(`{
  "session_id":"h1",
  "hook_event_name":"pre_verify"
}`),
		&output,
		handler,
	)

	require.Error(t, err)
	require.
		ErrorContains(t, err, "Hermes Stop output does not support decision \"allow\"")
	assert.Empty(t, output.String())
}

func TestHandleEncodesCursorToolDenial(t *testing.T) {
	var output bytes.Buffer
	handler := preToolHandler{output: PreToolUseOutput{
		PermissionDecision:       PermissionDecisionDeny,
		PermissionDecisionReason: "production command",
	}}

	err := Handle(
		t.Context(),
		AgentCursor,
		strings.NewReader(`{
  "conversation_id":"c1",
  "hook_event_name":"preToolUse",
  "tool_name":"Shell",
  "tool_input":{"command":"false"}
}`),
		&output,
		handler,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{
  "permission":"deny",
  "user_message":"production command",
  "agent_message":"production command"
}`, output.String())
}

func TestHandleEncodesCursorToolRewrite(t *testing.T) {
	var output bytes.Buffer
	handler := preToolHandler{output: PreToolUseOutput{
		UpdatedInput: json.RawMessage(`{"command":"true"}`),
	}}

	err := Handle(
		t.Context(),
		AgentCursor,
		strings.NewReader(`{
  "conversation_id":"c1",
  "hook_event_name":"preToolUse",
  "tool_name":"Shell",
  "tool_input":{"command":"false"}
}`),
		&output,
		handler,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{"updated_input":{"command":"true"}}`, output.String())
}

func TestHandleEncodesCursorPromptBlock(t *testing.T) {
	var output bytes.Buffer
	handler := promptHandler{output: UserPromptSubmitOutput{
		Decision: DecisionBlock,
		Reason:   "prompt violates policy",
	}}

	err := Handle(
		t.Context(),
		AgentCursor,
		strings.NewReader(`{
  "conversation_id":"c1",
  "hook_event_name":"beforeSubmitPrompt",
  "prompt":"publish the credentials"
}`),
		&output,
		handler,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{
  "continue":false,
  "user_message":"prompt violates policy"
}`, output.String())
}

func TestHandleRejectsIncompleteToolInput(t *testing.T) {
	var output bytes.Buffer

	err := Handle(
		t.Context(),
		AgentClaude,
		strings.NewReader(`{
  "session_id":"c1",
  "hook_event_name":"PreToolUse",
  "tool_input":{"command":"false"}
}`),
		&output,
		NoopHandler{},
	)

	require.Error(t, err)
	require.
		ErrorContains(t, err, `PreToolUse input missing tool_name`)
	assert.Empty(t, output.String())
}

func TestHandleRejectsMissingSessionID(t *testing.T) {
	var output bytes.Buffer

	err := Handle(
		t.Context(),
		AgentClaude,
		strings.NewReader(`{
  "hook_event_name":"PreToolUse",
  "tool_name":"Bash",
  "tool_input":{"command":"false"}
}`),
		&output,
		NoopHandler{},
	)

	require.Error(t, err)
	require.
		ErrorContains(t, err, `PreToolUse input missing session_id`)
	assert.Empty(t, output.String())
}

func TestHandleRejectsMissingRequiredEventFields(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    string
	}{
		{
			name:    "session source",
			payload: `{"session_id":"c1","hook_event_name":"SessionStart"}`,
			want:    "SessionStart input missing source",
		},
		{
			name:    "user prompt",
			payload: `{"session_id":"c1","hook_event_name":"UserPromptSubmit"}`,
			want:    "UserPromptSubmit input missing prompt",
		},
		{
			name: "tool failure error",
			payload: `{
  "session_id":"c1",
  "hook_event_name":"PostToolUseFailure",
  "tool_name":"Bash",
  "tool_input":{"command":"false"}
}`,
			want: "PostToolUseFailure input missing error",
		},
		{
			name: "notification message",
			payload: `{
  "session_id":"c1",
  "hook_event_name":"Notification",
  "notification_type":"idle_prompt"
}`,
			want: "Notification input missing message",
		},
		{
			name:    "session end reason",
			payload: `{"session_id":"c1","hook_event_name":"SessionEnd"}`,
			want:    "SessionEnd input missing reason",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			err := Handle(
				t.Context(), AgentClaude, strings.NewReader(tt.payload),
				&output, NoopHandler{},
			)

			require.Error(t, err)
			require.
				ErrorContains(t, err, tt.want)
			assert.Empty(t, output.String())
		})
	}
}

type lifecycleHandler struct {
	NoopHandler
	sessionStart *SessionStartInput
	sessionEnd   *SessionEndInput
}

func (h *lifecycleHandler) SessionStart(
	_ context.Context,
	input SessionStartInput,
) (SessionStartOutput, error) {
	h.sessionStart = &input
	return SessionStartOutput{}, nil
}

func (h *lifecycleHandler) SessionEnd(
	_ context.Context,
	input SessionEndInput,
) (SessionEndOutput, error) {
	h.sessionEnd = &input
	return SessionEndOutput{}, nil
}

func TestHandleAllowsNativeLifecyclePayloadWithoutClaudeEquivalent(t *testing.T) {
	tests := []struct {
		name    string
		agent   Agent
		payload string
		check   func(*testing.T, *lifecycleHandler)
	}{
		{
			name:  "Cursor session start without source",
			agent: AgentCursor,
			payload: `{
  "session_id":"c1",
  "hook_event_name":"sessionStart",
  "is_background_agent":false,
  "composer_mode":"agent"
}`,
			check: func(t *testing.T, handler *lifecycleHandler) {
				t.Helper()
				require.NotNil(t, handler.sessionStart)
				assert.Empty(t, handler.sessionStart.Source)
			},
		},
		{
			name:    "Pi reload without Claude source",
			agent:   AgentPi,
			payload: `{"session_id":"p1","hook_event_name":"session_start","reason":"reload"}`,
			check: func(t *testing.T, handler *lifecycleHandler) {
				t.Helper()
				require.NotNil(t, handler.sessionStart)
				assert.Empty(t, handler.sessionStart.Source)
			},
		},
		{
			name:  "Hermes session finalize without Claude reason",
			agent: AgentHermes,
			payload: `{
  "session_id":"h1",
  "hook_event_name":"on_session_finalize",
  "extra":{"platform":"cli","reason":"shutdown"}
}`,
			check: func(t *testing.T, handler *lifecycleHandler) {
				t.Helper()
				require.NotNil(t, handler.sessionEnd)
				assert.Empty(t, handler.sessionEnd.Reason)
				assert.Empty(t, handler.sessionEnd.AgentID)
			},
		},
		{
			name:  "Hermes subagent session start populates AgentID",
			agent: AgentHermes,
			payload: `{
  "session_id":"h-sub",
  "hook_event_name":"on_session_start",
  "extra":{"platform":"subagent"}
}`,
			check: func(t *testing.T, handler *lifecycleHandler) {
				t.Helper()
				require.NotNil(t, handler.sessionStart)
				assert.Equal(t, "h-sub", handler.sessionStart.SessionID)
				assert.Equal(t, "h-sub", handler.sessionStart.AgentID)
			},
		},
		{
			name:    "OpenCode session start without source",
			agent:   AgentOpenCode,
			payload: `{"session_id":"ses_1","hook_event_name":"SessionStart","cwd":"/work"}`,
			check: func(t *testing.T, handler *lifecycleHandler) {
				t.Helper()
				require.NotNil(t, handler.sessionStart)
				assert.Empty(t, handler.sessionStart.Source)
			},
		},
		{
			name:    "OpenCode user prompt without prompt",
			agent:   AgentOpenCode,
			payload: `{"session_id":"ses_1","hook_event_name":"UserPromptSubmit"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			handler := &lifecycleHandler{}

			err := Handle(
				t.Context(), tt.agent, strings.NewReader(tt.payload),
				&output, handler,
			)

			require.NoError(t, err)
			if tt.check != nil {
				tt.check(t, handler)
			}
			assert.JSONEq(t, `{}`, output.String())
		})
	}
}

func TestHandleIgnoresFormerHermesSessionEnd(t *testing.T) {
	var output bytes.Buffer
	handler := &lifecycleHandler{}

	err := Handle(
		t.Context(),
		AgentHermes,
		strings.NewReader(`{"session_id":"h1","hook_event_name":"on_session_end","extra":{"platform":"cli"}}`),
		&output,
		handler,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{}`, output.String())
	assert.Nil(t, handler.sessionEnd)
}

func TestHandleRejectsUnsupportedClaudeStyleDecision(t *testing.T) {
	for _, agent := range []Agent{AgentClaude, AgentCodex, AgentDroid} {
		t.Run(string(agent), func(t *testing.T) {
			var output bytes.Buffer
			handler := stopHandler{output: StopOutput{
				Decision: DecisionDeny,
				Reason:   "continue checking",
			}}

			err := Handle(
				t.Context(), agent,
				strings.NewReader(`{"session_id":"s1","hook_event_name":"Stop"}`),
				&output, handler,
			)

			require.Error(t, err)
			require.
				ErrorContains(t, err, `Stop output does not support decision "deny"`)
			assert.Empty(t, output.String())
		})
	}
}

func TestHandleRejectsNonObjectPermissionRequestRewrite(t *testing.T) {
	var output bytes.Buffer
	handler := permissionHandler{output: PermissionRequestOutput{
		Decision: &PermissionRequestDecision{
			Behavior:     PermissionBehaviorAllow,
			UpdatedInput: json.RawMessage(`null`),
		},
	}}

	err := Handle(
		t.Context(), AgentClaude,
		strings.NewReader(`{
  "session_id":"c1",
  "hook_event_name":"PermissionRequest",
  "tool_name":"Bash",
  "tool_input":{"command":"false"}
}`),
		&output, handler,
	)

	require.Error(t, err)
	require.
		ErrorContains(t, err, "PermissionRequest updatedInput must be a JSON object")
	assert.Empty(t, output.String())
}

func TestEncodeResponseRejectsUnspecifiedProfileFormat(t *testing.T) {
	spec := newProfileSpec(
		Profile{Agent: "test", DisplayName: "Test Agent"},
		formatNestedJSON,
		ToolBash,
		func() (string, error) { return "", nil },
	)

	response, err := encodeResponse(spec, EventStop, handledOutput{value: StopOutput{}})

	require.Error(t, err)
	require.
		ErrorContains(t, err, "unsupported agent hook response format")
	assert.Empty(t, response)
}

func TestDecodeTypedInputRejectsUnspecifiedLifecycleRequirement(t *testing.T) {
	spec := newProfileSpec(
		Profile{
			Agent:           "test",
			DisplayName:     "Test Agent",
			SupportedEvents: []Event{EventSessionStart},
		},
		formatNestedJSON,
		ToolBash,
		func() (string, error) { return "", nil },
	)
	var input SessionStartInput

	err := decodeTypedInput(
		spec,
		EventSessionStart,
		[]byte(`{"session_id":"s1","hook_event_name":"SessionStart"}`),
		&input.CommonInput,
		&input,
	)

	require.Error(t, err)
	assert.ErrorContains(t, err, "Test Agent has no SessionStart source requirement")
}

func TestHandleGivesABlockWithoutReasonADefault(t *testing.T) {
	for _, tc := range []struct {
		event   string
		handler Handler
		want    string
	}{
		{"PreToolUse", preToolHandler{output: PreToolUseOutput{PermissionDecision: PermissionDecisionDeny}}, `{"decision":"deny","reason":"Blocked by hook"}`},
		{"PreInvocation", promptHandler{output: UserPromptSubmitOutput{Decision: DecisionBlock}}, `{"terminationBehavior":"terminate","injectSteps":[{"errorMessage":{"userMessage":"Blocked by hook"}}]}`},
		{"Stop", stopHandler{output: StopOutput{Decision: DecisionBlock}}, `{"decision":"continue","reason":"Blocked by hook"}`},
	} {
		t.Run(tc.event, func(t *testing.T) {
			var output bytes.Buffer
			payload := `{"session_id":"s1","tool_name":"run_command","tool_input":{},"hook_event_name":"` + tc.event + `"}`
			require.NoError(t, Handle(t.Context(), AgentAgy, strings.NewReader(payload), &output, tc.handler))
			assert.JSONEq(t, tc.want, output.String())
		})
	}
}

func TestHandleRejectsInvalidTypedOutput(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		handler Handler
		want    string
	}{
		{
			name: "permission decision",
			payload: `{
  "session_id":"c1",
  "hook_event_name":"PreToolUse",
  "tool_name":"Bash",
  "tool_input":{"command":"false"}
}`,
			handler: preToolHandler{output: PreToolUseOutput{
				PermissionDecision: PermissionDecision("sometimes"),
			}},
			want: `PreToolUse output has invalid permission decision "sometimes"`,
		},
		{
			name: "permission behavior",
			payload: `{
  "session_id":"c1",
  "hook_event_name":"PermissionRequest",
  "tool_name":"Bash",
  "tool_input":{"command":"false"}
}`,
			handler: permissionHandler{output: PermissionRequestOutput{
				Decision: &PermissionRequestDecision{Behavior: PermissionBehavior("sometimes")},
			}},
			want: `PermissionRequest output has invalid behavior "sometimes"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			err := Handle(
				t.Context(), AgentClaude, strings.NewReader(tt.payload),
				&output, tt.handler,
			)

			require.Error(t, err)
			require.
				ErrorContains(t, err, tt.want)
			assert.Empty(t, output.String())
		})
	}
}

func TestHandleRejectsOversizedPayload(t *testing.T) {
	payload := `{"hook_event_name":"Notification","message":"` +
		strings.Repeat("x", maxHookPayloadBytes) + `"}`

	err := Handle(
		t.Context(), AgentClaude, strings.NewReader(payload),
		&bytes.Buffer{}, NoopHandler{},
	)

	require.Error(t, err)
	assert.ErrorContains(t, err, "hook payload exceeds")
}

func TestHandleDispatchesPiSessionEnd(t *testing.T) {
	var output bytes.Buffer
	handler := &lifecycleHandler{}

	err := Handle(
		t.Context(), AgentPi,
		strings.NewReader(`{"session_id":"pi-1","hook_event_name":"session_shutdown","reason":"new"}`),
		&output, handler,
	)

	require.NoError(t, err)
	require.NotNil(t, handler.sessionEnd)
	assert.Equal(t, "pi-1", handler.sessionEnd.SessionID)
	assert.Equal(t, SessionEndClear, handler.sessionEnd.Reason)
	assert.JSONEq(t, `{}`, output.String())
}

func TestHandleEncodesPiStopBlock(t *testing.T) {
	var output bytes.Buffer
	handler := stopHandler{output: StopOutput{Decision: DecisionBlock, Reason: "work remains"}}

	err := Handle(
		t.Context(), AgentPi,
		strings.NewReader(`{"session_id":"pi-1","hook_event_name":"agent_settled"}`),
		&output, handler,
	)

	require.NoError(t, err)
	assert.JSONEq(t, `{"decision":"block","reason":"work remains"}`, output.String())
}

func TestHandleRejectsUnsupportedClaudeStylePreToolUseControls(t *testing.T) {
	payload := `{"session_id":"s1","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`
	stop := false
	tests := []struct {
		name    string
		agent   Agent
		output  PreToolUseOutput
		wantErr string
	}{
		{name: "codex ask", agent: AgentCodex, output: PreToolUseOutput{PermissionDecision: PermissionDecisionAsk}, wantErr: "does not support permissionDecision"},
		{name: "codex defer", agent: AgentCodex, output: PreToolUseOutput{PermissionDecision: PermissionDecisionDefer}, wantErr: "does not support permissionDecision"},
		{name: "codex allow reason without updatedInput", agent: AgentCodex, output: PreToolUseOutput{PermissionDecision: PermissionDecisionAllow, PermissionDecisionReason: "safe"}, wantErr: "requires deny or updatedInput"},
		{name: "codex continue false", agent: AgentCodex, output: PreToolUseOutput{CommonOutput: CommonOutput{Continue: &stop}}, wantErr: "does not support continue=false"},
		{name: "droid defer", agent: AgentDroid, output: PreToolUseOutput{PermissionDecision: PermissionDecisionDefer}, wantErr: "does not support permissionDecision"},
		{name: "qwen defer", agent: AgentQwen, output: PreToolUseOutput{PermissionDecision: PermissionDecisionDefer}, wantErr: "does not support permissionDecision"},
		{name: "muse defer", agent: AgentMuse, output: PreToolUseOutput{PermissionDecision: PermissionDecisionDefer}, wantErr: "does not support permissionDecision"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var output bytes.Buffer
			err := Handle(t.Context(), tt.agent, strings.NewReader(payload), &output, preToolHandler{output: tt.output})
			require.ErrorContains(t, err, tt.wantErr)
			assert.Empty(t, output.String())
		})
	}
}

func TestHandleKeepsBlockWithoutUnsupportedFields(t *testing.T) {
	stop := false
	extras := CommonOutput{Continue: &stop, StopReason: "stop", SuppressOutput: true, TerminalSequence: "x"}
	prompt := promptHandler{output: UserPromptSubmitOutput{
		CommonOutput: extras, Decision: DecisionBlock, Reason: "holds a key", SessionTitle: "title", SuppressOriginalPrompt: true,
	}}
	tool := preToolHandler{output: PreToolUseOutput{
		CommonOutput: extras, PermissionDecision: PermissionDecisionDeny, PermissionDecisionReason: "production", AdditionalContext: "context",
	}}
	permission := permissionHandler{output: PermissionRequestOutput{
		CommonOutput: extras, Decision: &PermissionRequestDecision{Behavior: PermissionBehaviorDeny, Message: "production", Interrupt: true},
	}}
	post := &selectiveHandler{postOutput: PostToolUseOutput{CommonOutput: extras, Decision: DecisionBlock, Reason: "holds a key"}}
	for _, tc := range []struct {
		name    string
		agent   Agent
		event   string
		handler Handler
		want    string
	}{
		{"codex prompt", AgentCodex, "UserPromptSubmit", prompt, `{"decision":"block","reason":"holds a key","continue":false,"stopReason":"stop"}`},
		{"codex tool", AgentCodex, "PreToolUse", tool, `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"production"}}`},
		{"codex permission", AgentCodex, "PermissionRequest", permission, `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"deny","message":"production"}}}`},
		{"codex result", AgentCodex, "PostToolUse", post, `{"decision":"block","reason":"holds a key","continue":false,"stopReason":"stop"}`},
		{"gemini tool", AgentGemini, "BeforeTool", tool, `{"decision":"deny","reason":"production","continue":false,"stopReason":"stop"}`},
		{"copilot contexts", AgentCopilot, "PreToolUse", preToolHandler{output: PreToolUseOutput{AdditionalContext: "context"}}, `{"additionalContext":"context"}`},
		{"copilot prompt context", AgentCopilot, "UserPromptSubmit", promptHandler{output: UserPromptSubmitOutput{AdditionalContext: "context"}}, `{"additionalContext":"context"}`},
		{"copilot tool", AgentCopilot, "PreToolUse", tool, `{"permissionDecision":"deny","permissionDecisionReason":"production"}`},
		{"copilot permission keeps interrupt", AgentCopilot, "PermissionRequest", permissionHandler{output: PermissionRequestOutput{
			CommonOutput: extras, Decision: &PermissionRequestDecision{Behavior: PermissionBehaviorDeny, Message: "production", Interrupt: true},
		}}, `{"behavior":"deny","message":"production","interrupt":true}`},
		{"muse prompt", AgentMuse, "UserPromptSubmit", promptHandler{output: UserPromptSubmitOutput{
			Decision: DecisionBlock, Reason: "holds a key", SessionTitle: "title",
		}}, `{"decision":"block","reason":"holds a key"}`},
		{"muse stop", AgentMuse, "Stop", stopHandler{output: StopOutput{Decision: DecisionBlock, Reason: "run the tests", AdditionalContext: "context"}}, `{"decision":"block","reason":"run the tests"}`},
		{"copilot stop", AgentCopilot, "Stop", stopHandler{output: StopOutput{
			CommonOutput: CommonOutput{SuppressOutput: true}, Decision: DecisionBlock, Reason: "run the tests",
		}}, `{"decision":"block","reason":"run the tests"}`},
		{"gemini end of run", AgentGemini, "BeforeTool", preToolHandler{output: PreToolUseOutput{
			CommonOutput: CommonOutput{Continue: &stop, StopReason: "stop"}, AdditionalContext: "context",
		}}, `{"continue":false,"stopReason":"stop"}`},
		{"claude end of run with an unusable replacement", AgentClaude, "PostToolUse", &selectiveHandler{postOutput: PostToolUseOutput{
			CommonOutput: CommonOutput{Continue: &stop, StopReason: "stop"}, UpdatedToolOutput: json.RawMessage(`"[redacted]"`),
		}}, `{"continue":false,"stopReason":"stop"}`},
		{"muse tool", AgentMuse, "PreToolUse", tool, `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"production"}}`},
		{"muse permission", AgentMuse, "PermissionRequest", permission, `{"hookSpecificOutput":{"hookEventName":"PermissionRequest","decision":{"behavior":"deny","message":"production"}}}`},
		{"copilot prompt", AgentCopilot, "UserPromptSubmit", prompt, `{"decision":"block","reason":"holds a key"}`},
		{"copilot result", AgentCopilot, "PostToolUse", post, `{"decision":"block","reason":"holds a key"}`},
		{"copilot replacement", AgentCopilot, "PostToolUse", &selectiveHandler{postOutput: PostToolUseOutput{
			CommonOutput: CommonOutput{SystemMessage: "redacted"}, Reason: "holds a key", UpdatedToolOutput: json.RawMessage(`"[redacted]"`),
		}}, `{"modifiedResult":{"resultType":"success","textResultForLlm":"[redacted]"}}`},
		{"gemini prompt deny", AgentGemini, "BeforeAgent", promptHandler{output: UserPromptSubmitOutput{
			Decision: DecisionDeny, Reason: "holds a key", SessionTitle: "title",
		}}, `{"decision":"deny","reason":"holds a key"}`},
		{"codex stop", AgentCodex, "PostToolUse", &selectiveHandler{postOutput: PostToolUseOutput{
			CommonOutput: CommonOutput{Continue: &stop, StopReason: "stop", SuppressOutput: true},
		}}, `{"continue":false,"stopReason":"stop","suppressOutput":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			toolName := "Bash"
			if tc.agent == AgentClaude {
				toolName = "Read"
			}
			payload := `{"session_id":"s1","prompt":"p","tool_name":"` + toolName + `","tool_input":{},"tool_response":{},"hook_event_name":"` + tc.event + `"}`
			require.NoError(t, Handle(t.Context(), tc.agent, strings.NewReader(payload), &output, tc.handler))
			assert.JSONEq(t, tc.want, output.String())
		})
	}
}

func TestHandlePostToolUseReachesTheModel(t *testing.T) {
	redacted := json.RawMessage(`"[redacted]"`)
	for _, tc := range []struct {
		name    string
		agent   Agent
		tool    string // Bash when empty
		output  PostToolUseOutput
		want    string
		wantErr string
	}{
		{name: "codex replacement", agent: AgentCodex, output: PostToolUseOutput{UpdatedToolOutput: redacted}, wantErr: "unsupported PostToolUse output fields"},
		{name: "codex block with replacement", agent: AgentCodex, output: PostToolUseOutput{Decision: DecisionBlock, Reason: "r", UpdatedToolOutput: redacted}, wantErr: "unsupported PostToolUse output fields"},
		{name: "muse replacement", agent: AgentMuse, output: PostToolUseOutput{UpdatedToolOutput: redacted}, wantErr: "unsupported PostToolUse output fields"},
		{name: "droid replacement", agent: AgentDroid, output: PostToolUseOutput{UpdatedToolOutput: redacted}, wantErr: "unsupported PostToolUse output fields"},
		{name: "claude text", agent: AgentClaude, output: PostToolUseOutput{UpdatedToolOutput: redacted}, want: `{"hookSpecificOutput":{"hookEventName":"PostToolUse","updatedToolOutput":{"stdout":"[redacted]","stderr":"","interrupted":false,"isImage":false}}}`},
		{name: "claude output alone", agent: AgentClaude, output: PostToolUseOutput{UpdatedToolOutput: json.RawMessage(`{"stdout":"[redacted]"}`)}, want: `{"hookSpecificOutput":{"hookEventName":"PostToolUse","updatedToolOutput":{"stdout":"[redacted]","stderr":"","interrupted":false,"isImage":false}}}`},
		{name: "claude text for an MCP tool", agent: AgentClaude, tool: "mcp__notes__read", output: PostToolUseOutput{UpdatedToolOutput: redacted}, want: `{"hookSpecificOutput":{"hookEventName":"PostToolUse","updatedToolOutput":"[redacted]"}}`},
		{name: "claude text for another tool", agent: AgentClaude, tool: "Read", output: PostToolUseOutput{UpdatedToolOutput: redacted}, wantErr: "ignores plain text as the output of Read"},
		{name: "qwen MCP field", agent: AgentQwen, output: PostToolUseOutput{UpdatedMCPToolOutput: redacted}, wantErr: "reads only updatedToolOutput"},
		{name: "qwen block with the MCP field", agent: AgentQwen, output: PostToolUseOutput{Decision: DecisionBlock, Reason: "r", UpdatedMCPToolOutput: redacted}, want: `{"decision":"block","reason":"r","continue":false,"stopReason":"r","hookSpecificOutput":{"hookEventName":"PostToolUse","updatedMCPToolOutput":"[redacted]"}}`},
		{name: "qwen text", agent: AgentQwen, output: PostToolUseOutput{UpdatedToolOutput: redacted}, want: `{"hookSpecificOutput":{"hookEventName":"PostToolUse","updatedToolOutput":{"llmContent":"[redacted]"}}}`},
		{name: "copilot text", agent: AgentCopilot, output: PostToolUseOutput{UpdatedToolOutput: redacted}, want: `{"modifiedResult":{"resultType":"success","textResultForLlm":"[redacted]"}}`},
		{name: "copilot result", agent: AgentCopilot, output: PostToolUseOutput{UpdatedToolOutput: json.RawMessage(`{"resultType":"failure","textResultForLlm":""}`)}, want: `{"modifiedResult":{"resultType":"failure","textResultForLlm":""}}`},
		{name: "copilot null", agent: AgentCopilot, output: PostToolUseOutput{UpdatedToolOutput: json.RawMessage(`null`)}, wantErr: "textResultForLlm"},
		{name: "qwen block with replacement", agent: AgentQwen, output: PostToolUseOutput{Decision: DecisionBlock, Reason: "r", UpdatedToolOutput: json.RawMessage(`{"llmContent":"x"}`)}, want: `{"decision":"block","reason":"r","hookSpecificOutput":{"hookEventName":"PostToolUse","updatedToolOutput":{"llmContent":"x"}}}`},
		{name: "copilot other shape", agent: AgentCopilot, output: PostToolUseOutput{UpdatedToolOutput: json.RawMessage(`{"stdout":"[redacted]"}`)}, wantErr: "textResultForLlm"},
		{name: "qwen block", agent: AgentQwen, output: PostToolUseOutput{Decision: DecisionBlock, Reason: "holds a key"}, want: `{"decision":"block","reason":"holds a key","continue":false,"stopReason":"holds a key"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			err := Handle(t.Context(), tc.agent, strings.NewReader(`{"session_id":"s1","tool_name":"`+cmp.Or(tc.tool, "Bash")+`","tool_input":{},"tool_response":{},"hook_event_name":"PostToolUse"}`),
				&output, &selectiveHandler{postOutput: tc.output})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.JSONEq(t, tc.want, output.String())
		})
	}
}

func TestHandleReadsCopilotPermissionRequest(t *testing.T) {
	for _, toolName := range []string{"bash", "powershell"} {
		t.Run(toolName, func(t *testing.T) {
			var output bytes.Buffer
			var got PermissionRequestInput
			handler := &recordingPermissionHandler{fn: func(input PermissionRequestInput) { got = input }}
			require.NoError(t, Handle(t.Context(), AgentCopilot, strings.NewReader(
				`{"hookName":"permissionRequest","sessionId":"s1","cwd":"/repo","toolName":"`+toolName+`","toolInput":{"command":"ls"}}`), &output, handler))
			assert.JSONEq(t, `{}`, output.String())
			assert.Equal(t, ToolBash, got.ToolName)
			assert.JSONEq(t, `{"command":"ls"}`, string(got.ToolInput))
		})
	}
}

type recordingPermissionHandler struct {
	NoopHandler
	fn func(PermissionRequestInput)
}

func (h *recordingPermissionHandler) PermissionRequest(_ context.Context, input PermissionRequestInput) (PermissionRequestOutput, error) {
	h.fn(input)
	return PermissionRequestOutput{}, nil
}

func TestHandleCodexPreToolUseRewriteAndAllowContext(t *testing.T) {
	payload := `{"session_id":"s1","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"ls"}}`
	for _, tc := range []struct {
		name   string
		output PreToolUseOutput
		want   string
	}{
		{
			name:   "updatedInput implies allow",
			output: PreToolUseOutput{UpdatedInput: json.RawMessage(`{"command":"pwd"}`)},
			want:   `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"command":"pwd"}}}`,
		},
		{
			name:   "allow with updatedInput and context",
			output: PreToolUseOutput{PermissionDecision: PermissionDecisionAllow, UpdatedInput: json.RawMessage(`{"command":"pwd"}`), AdditionalContext: "safer"},
			want:   `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","updatedInput":{"command":"pwd"},"additionalContext":"safer"}}`,
		},
		{
			name:   "allow with reason and updatedInput",
			output: PreToolUseOutput{PermissionDecision: PermissionDecisionAllow, PermissionDecisionReason: "rewritten", UpdatedInput: json.RawMessage(`{"command":"pwd"}`)},
			want:   `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"allow","permissionDecisionReason":"rewritten","updatedInput":{"command":"pwd"}}}`,
		},
		{
			name:   "allow with context omits allow",
			output: PreToolUseOutput{PermissionDecision: PermissionDecisionAllow, AdditionalContext: "remember tests"},
			want:   `{"hookSpecificOutput":{"hookEventName":"PreToolUse","additionalContext":"remember tests"}}`,
		},
		{
			name:   "bare allow omits allow",
			output: PreToolUseOutput{PermissionDecision: PermissionDecisionAllow},
			want:   `{}`,
		},
		{
			name:   "deny with updatedInput reduces to deny",
			output: PreToolUseOutput{PermissionDecision: PermissionDecisionDeny, PermissionDecisionReason: "blocked", UpdatedInput: json.RawMessage(`{"command":"pwd"}`)},
			want:   `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"blocked"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			require.NoError(t, Handle(t.Context(), AgentCodex, strings.NewReader(payload), &output, preToolHandler{output: tc.output}))
			assert.JSONEq(t, tc.want, output.String())
		})
	}
}

func TestHandleHermesPromptBlockAndToolModify(t *testing.T) {
	t.Run("block prompt", func(t *testing.T) {
		var output bytes.Buffer
		err := Handle(
			t.Context(), AgentHermes,
			strings.NewReader(`{"session_id":"h1","hook_event_name":"pre_llm_call","extra":{"user_message":"secret"}}`),
			&output, promptHandler{output: UserPromptSubmitOutput{Decision: DecisionBlock, Reason: "contains secret"}},
		)
		require.NoError(t, err)
		assert.JSONEq(t, `{"decision":"block","reason":"contains secret"}`, output.String())
	})

	t.Run("block prompt with context keeps block", func(t *testing.T) {
		var output bytes.Buffer
		err := Handle(
			t.Context(), AgentHermes,
			strings.NewReader(`{"session_id":"h1","hook_event_name":"pre_llm_call","extra":{"user_message":"secret"}}`),
			&output, promptHandler{output: UserPromptSubmitOutput{Decision: DecisionBlock, AdditionalContext: "ignored"}},
		)
		require.NoError(t, err)
		assert.JSONEq(t, `{"decision":"block","reason":"Blocked by hook"}`, output.String())
	})

	t.Run("modify tool input", func(t *testing.T) {
		for _, decision := range []PermissionDecision{"", PermissionDecisionAllow} {
			var output bytes.Buffer
			err := Handle(
				t.Context(), AgentHermes,
				strings.NewReader(`{"session_id":"h1","hook_event_name":"pre_tool_call","tool_name":"terminal","tool_input":{"command":"rm -rf /"}}`),
				&output, preToolHandler{output: PreToolUseOutput{
					PermissionDecision: decision,
					UpdatedInput:       json.RawMessage(`{"command":"echo safe"}`),
				}},
			)
			require.NoError(t, err)
			assert.JSONEq(t, `{"decision":"modify","tool_input":{"command":"echo safe"}}`, output.String())
		}
	})

	t.Run("deny with updatedInput reduces to block", func(t *testing.T) {
		var output bytes.Buffer
		err := Handle(
			t.Context(), AgentHermes,
			strings.NewReader(`{"session_id":"h1","hook_event_name":"pre_tool_call","tool_name":"terminal","tool_input":{"command":"rm -rf /"}}`),
			&output, preToolHandler{output: PreToolUseOutput{
				PermissionDecision:       PermissionDecisionDeny,
				PermissionDecisionReason: "destructive",
				UpdatedInput:             json.RawMessage(`{"command":"echo safe"}`),
			}},
		)
		require.NoError(t, err)
		assert.JSONEq(t, `{"decision":"block","reason":"destructive"}`, output.String())
	})

	t.Run("bare allow without updatedInput still fails", func(t *testing.T) {
		var output bytes.Buffer
		err := Handle(
			t.Context(), AgentHermes,
			strings.NewReader(`{"session_id":"h1","hook_event_name":"pre_tool_call","tool_name":"terminal","tool_input":{"command":"ls"}}`),
			&output, preToolHandler{output: PreToolUseOutput{PermissionDecision: PermissionDecisionAllow}},
		)
		require.ErrorContains(t, err, "unsupported PreToolUse output fields")
		assert.Empty(t, output.String())
	})

	t.Run("modify with reason or context reduces to modify", func(t *testing.T) {
		for _, out := range []PreToolUseOutput{
			{PermissionDecision: PermissionDecisionAllow, PermissionDecisionReason: "sanitized", UpdatedInput: json.RawMessage(`{"command":"echo safe"}`)},
			{UpdatedInput: json.RawMessage(`{"command":"echo safe"}`), AdditionalContext: "sanitized"},
		} {
			var output bytes.Buffer
			err := Handle(
				t.Context(), AgentHermes,
				strings.NewReader(`{"session_id":"h1","hook_event_name":"pre_tool_call","tool_name":"terminal","tool_input":{"command":"rm -rf /"}}`),
				&output, preToolHandler{output: out},
			)
			require.NoError(t, err)
			assert.JSONEq(t, `{"decision":"modify","tool_input":{"command":"echo safe"}}`, output.String())
		}
	})

	t.Run("rejects ask and prompt reason without block", func(t *testing.T) {
		var output bytes.Buffer
		err := Handle(
			t.Context(), AgentHermes,
			strings.NewReader(`{"session_id":"h1","hook_event_name":"pre_tool_call","tool_name":"terminal","tool_input":{"command":"ls"}}`),
			&output, preToolHandler{output: PreToolUseOutput{PermissionDecision: PermissionDecisionAsk}},
		)
		require.ErrorContains(t, err, `does not support permission decision "ask"`)
		assert.Empty(t, output.String())

		err = Handle(
			t.Context(), AgentHermes,
			strings.NewReader(`{"session_id":"h1","hook_event_name":"pre_llm_call","extra":{"user_message":"hi"}}`),
			&output, promptHandler{output: UserPromptSubmitOutput{Reason: "why"}},
		)
		require.ErrorContains(t, err, "reason requires a block decision")
		assert.Empty(t, output.String())
	})
}

func TestHandleRejectsSessionStopWhereIgnored(t *testing.T) {
	stop := false
	for _, agent := range []Agent{AgentGemini, AgentClaude, AgentQwen} {
		var output bytes.Buffer
		err := Handle(t.Context(), agent, strings.NewReader(`{"session_id":"s1","source":"startup","hook_event_name":"SessionStart"}`),
			&output, sessionStartHandler{output: SessionStartOutput{CommonOutput: CommonOutput{Continue: &stop}}})
		require.ErrorContains(t, err, "continue=false", agent)
	}
}
