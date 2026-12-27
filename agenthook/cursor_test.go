package agenthook

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cursorHandler answers every event with context, except Stop, which it blocks.
type cursorHandler struct {
	NoopHandler
	failure PostToolUseFailureInput
	stop    StopInput
}

func (*cursorHandler) SessionStart(context.Context, SessionStartInput) (SessionStartOutput, error) {
	return SessionStartOutput{AdditionalContext: "context"}, nil
}

func (*cursorHandler) UserPromptSubmit(context.Context, UserPromptSubmitInput) (UserPromptSubmitOutput, error) {
	return UserPromptSubmitOutput{AdditionalContext: "context"}, nil
}

func (*cursorHandler) PreToolUse(context.Context, PreToolUseInput) (PreToolUseOutput, error) {
	return PreToolUseOutput{AdditionalContext: "context"}, nil
}

func (*cursorHandler) PostToolUse(context.Context, PostToolUseInput) (PostToolUseOutput, error) {
	return PostToolUseOutput{AdditionalContext: "context"}, nil
}

func (h *cursorHandler) PostToolUseFailure(_ context.Context, input PostToolUseFailureInput) (PostToolUseFailureOutput, error) {
	h.failure = input
	return PostToolUseFailureOutput{AdditionalContext: "context"}, nil
}

func (h *cursorHandler) Stop(_ context.Context, input StopInput) (StopOutput, error) {
	h.stop = input
	return StopOutput{Decision: DecisionBlock, Reason: "run the tests"}, nil
}

func TestHandleSpeaksCursor(t *testing.T) {
	handler := &cursorHandler{}
	for event, want := range map[string]string{
		"sessionStart":       `{"additional_context":"context"}`,
		"beforeSubmitPrompt": `{"additional_context":"context"}`,
		"preToolUse":         `{"additional_context":"context"}`,
		"postToolUse":        `{"additional_context":"context"}`,
		"postToolUseFailure": `{"additional_context":"context"}`,
		"stop":               `{"followup_message":"run the tests"}`,
	} {
		payload := `{"conversation_id":"c1","cursor_version":"1.7.2","hook_event_name":"` + event + `","workspace_roots":["/work","/other"],
			"prompt":"p","tool_name":"Shell","tool_input":{},"tool_output":"{}","error_message":"timed out","duration":5000.125,"loop_count":1}`
		var output bytes.Buffer
		require.NoError(t, Handle(t.Context(), AgentCursor, strings.NewReader(payload), &output, handler), event)
		assert.JSONEq(t, want, output.String(), event)

		// Cursor also runs the hook installed for Claude Code.
		output.Reset()
		require.NoError(t, Handle(t.Context(), AgentClaude, strings.NewReader(payload), &output, handler), event)
		assert.JSONEq(t, `{}`, output.String(), event)
	}
	assert.Equal(t, "timed out", handler.failure.Error)
	assert.Equal(t, int64(5000), handler.failure.DurationMS)
	assert.Equal(t, "/work", handler.failure.CWD)
	assert.True(t, handler.stop.StopHookActive)
}

func TestCursorReadsCommandsThatLookLikeComments(t *testing.T) {
	const command = "/opt/hook --server http://127.0.0.1:7373 ///x/*value*/ " + testMarker
	path := filepath.Join(t.TempDir(), "hooks.json")
	// An earlier kit wrote this config, which stops every hook in it.
	require.NoError(t, os.WriteFile(path, []byte(`{
  "hooks": {
    "stop": [
      {
        "command": "`+command+`",
        "type": "command"
      }
    ]
  },
  "version": 1
}
`), 0o600))
	opts := InstallOptions{ConfigPath: path, Command: command, Marker: testMarker, Hooks: []Hook{{Event: EventStop}}}

	_, err := Install(AgentCursor, opts)
	require.NoError(t, err)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	// Cursor strips the config this way before it parses the rest.
	stripped := regexp.MustCompile(`(?m)//.*$`).ReplaceAll(data, nil)
	stripped = regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAll(stripped, nil)
	root, err := decodeJSONConfig(path, stripped)
	require.NoError(t, err)
	assert.Equal(t, command, root["hooks"].(map[string]any)["stop"].([]any)[0].(map[string]any)["command"])

	again, err := Install(AgentCursor, opts)
	require.NoError(t, err)
	assert.False(t, again.Changed)
}
