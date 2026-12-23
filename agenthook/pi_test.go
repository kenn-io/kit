package agenthook

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type piFixtureHandler struct{ NoopHandler }

func piFixtureLog(line string) {
	file, err := os.OpenFile(os.Getenv("PI_FIXTURE_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = fmt.Fprintln(file, line)
	}
	if err != nil {
		panic(err)
	}
	_ = file.Close()
}

func (piFixtureHandler) PreToolUse(_ context.Context, input PreToolUseInput) (PreToolUseOutput, error) {
	piFixtureLog("pre " + input.ToolName)
	if strings.Contains(string(input.ToolInput), "rm -rf") {
		return PreToolUseOutput{PermissionDecision: PermissionDecisionDeny, PermissionDecisionReason: "not allowed"}, nil
	}
	return PreToolUseOutput{}, nil
}

func (piFixtureHandler) PostToolUse(_ context.Context, input PostToolUseInput) (PostToolUseOutput, error) {
	piFixtureLog("post " + input.ToolUseID)
	return PostToolUseOutput{AdditionalContext: "one finding"}, nil
}

func (piFixtureHandler) PostToolUseFailure(_ context.Context, input PostToolUseFailureInput) (PostToolUseFailureOutput, error) {
	piFixtureLog("failed " + input.Error)
	return PostToolUseFailureOutput{}, nil
}

func (piFixtureHandler) Stop(_ context.Context, input StopInput) (StopOutput, error) {
	piFixtureLog(fmt.Sprintf("stop active=%t %s", input.StopHookActive, input.LastAssistantMessage))
	if input.StopHookActive || input.LastAssistantMessage == "" {
		return StopOutput{}, nil
	}
	return StopOutput{Decision: DecisionBlock, Reason: "findings remain"}, nil
}

func TestPiFixtureHandler(t *testing.T) {
	if os.Getenv("PI_FIXTURE_LOG") == "" {
		return
	}
	if err := Handle(t.Context(), AgentPi, os.Stdin, os.Stdout, piFixtureHandler{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// piHost calls handlers the way Pi does: a throwing tool_call handler blocks
// the tool, and any other throw is an extension error.
const piHost = `import {writeFileSync} from "node:fs";import {pathToFileURL} from "node:url";
const [module, dir] = process.argv.slice(1);
const h = {}, out = [], file = dir + "/session.jsonl";
writeFileSync(file, "{}");
(await import(pathToFileURL(module))).default({
	on: (name, fn) => { h[name] = fn; },
	sendMessage: async (message, options) => { out.push({ sent: message.content, display: message.display, ...options }); },
});
const ctx = (extra) => ({ mode: "tui", cwd: dir, ui: { notify: (text) => out.push({ notify: text }) },
	sessionManager: { getSessionId: () => "pi-1", getSessionFile: () => file }, ...extra });
const fire = async (name, event, extra) => {
	try { const result = await h[name](event, ctx(extra)); if (result) out.push({ [name]: result }); }
	catch (error) { out.push({ threw: name + ": " + error.message }); }
};
const answer = (text, extra) => ({ outcome: "completed", toolResults: [], entries: [], continue: false,
	context: { pendingMessages: [] }, message: { content: [{ type: "text", text }] }, ...extra });
`

func runPiHost(t *testing.T, opts InstallOptions, script string) (result []map[string]any, log string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	dir := t.TempDir()
	opts.ConfigPath = filepath.Join(dir, "pi.mjs")
	opts.Marker = "fixture-marker"
	if opts.Executable == "" {
		opts.Executable = os.Args[0]
		opts.Arguments = []string{"-test.run=^TestPiFixtureHandler$", "fixture-marker"}
	}
	_, err = Install(AgentPi, opts)
	require.NoError(t, err)
	logPath := filepath.Join(dir, "log")
	require.NoError(t, os.WriteFile(logPath, nil, 0o600))
	cmd := exec.CommandContext(t.Context(), node, "--input-type=module", "-e", piHost+script+"\nconsole.log(JSON.stringify(out));", opts.ConfigPath, dir)
	cmd.Env = append(os.Environ(), "PI_FIXTURE_LOG="+logPath)
	output, err := cmd.CombinedOutput()
	require.NoError(t, err, string(output))
	require.NoError(t, json.Unmarshal(output, &result), string(output))
	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	return result, string(data)
}

func TestPiToolHooks(t *testing.T) {
	result, log := runPiHost(t, InstallOptions{Hooks: []Hook{
		{Event: EventPreToolUse, Matcher: ToolBash}, {Event: EventPostToolUse, Matcher: ToolBash}, {Event: EventPostToolUseFailure},
	}}, `
await fire("tool_call", { toolName: "bash", toolCallId: "1", input: { command: "rm -rf /" } });
await fire("tool_call", { toolName: "bash", toolCallId: "2", input: { command: "git commit" } });
await fire("tool_call", { toolName: "read", toolCallId: "3", input: {} });
await fire("tool_result", { toolName: "bash", toolCallId: "2", input: {}, content: [], isError: false });
await fire("tool_result", { toolName: "read", toolCallId: "3", input: {}, content: [{ type: "text", text: "no such file" }], isError: true });
await fire("tool_result", { toolName: "bash", toolCallId: "5", input: {}, content: [], isError: false });
await fire("tool_call", { toolName: "bash", toolCallId: "4", input: { command: "rm -rf /" } }, { mode: "print" });
await fire("turn_end", answer("", { toolResults: [{}] }));
await fire("tool_result", { toolName: "bash", toolCallId: "6", input: {}, content: [], isError: false });
await fire("turn_end", answer("", { toolResults: [{}] }), { signal: AbortSignal.abort() });
await fire("turn_end", answer("done"));`)

	assert.Equal(t, []map[string]any{
		{"tool_call": map[string]any{"block": true, "reason": "not allowed"}},
		{"sent": "one finding\n\none finding", "display": false, "triggerTurn": false},
	}, result, "all tools of a turn share one message, and Escape drops it")
	assert.Equal(t, "pre Bash\npre Bash\npost 2\nfailed no such file\npost 5\npost 6\n", log)
}

// Pi blocks a tool whose handler throws, so a hook command that was uninstalled
// or moved must not stop the user's shell commands.
func TestPiToolHookFailureDoesNotBlockTheTool(t *testing.T) {
	result, _ := runPiHost(t, InstallOptions{
		Executable: filepath.Join(t.TempDir(), "missing"), Arguments: []string{"fixture-marker"}, Hooks: []Hook{{Event: EventPreToolUse}},
	}, `await fire("tool_call", { toolName: "bash", toolCallId: "1", input: { command: "ls" } });`)

	require.Len(t, result, 1)
	assert.Contains(t, result[0]["notify"], "could not start")
}

func TestPiStopHookContinuesTheRunOnce(t *testing.T) {
	result, log := runPiHost(t, InstallOptions{Hooks: []Hook{{Event: EventStop}}}, `
await fire("before_agent_start", { prompt: "fix it" });
await fire("turn_end", answer("calling a tool", { toolResults: [{}] }));
await fire("turn_end", answer("queued", { context: { pendingMessages: [{}] } }));
await fire("turn_end", answer("done", { entries: [{ type: "custom" }] }));
await fire("turn_end", answer("fixed the findings"));
await fire("agent_settled", {});
await fire("before_agent_start", { prompt: "next" });
await fire("turn_end", answer("", { outcome: "aborted" }));
await fire("agent_settled", { aborted: true });`)

	assert.Equal(t, []map[string]any{{"turn_end": map[string]any{
		"continue": true,
		"entries": []any{
			map[string]any{"type": "custom"},
			map[string]any{"type": "custom_message", "customType": "agenthook", "content": "findings remain", "display": false},
		},
	}}}, result)
	assert.Equal(t, "stop active=false done\nstop active=true fixed the findings\nstop active=false \n", log)
}

// Before 0.87.0 turn_end carries no outcome and cannot continue a run.
func TestPiStopHookReportsOnceOnOlderPi(t *testing.T) {
	result, log := runPiHost(t, InstallOptions{Hooks: []Hook{{Event: EventStop}}}, `
await fire("turn_end", { message: { content: [] }, toolResults: [] });
await fire("agent_settled", {});`)

	assert.Empty(t, result)
	assert.Equal(t, "stop active=false \n", log)
}

func TestPiStopHookHonorsEscape(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	result, _ := runPiHost(t, InstallOptions{
		Executable: node, Arguments: []string{"-e", `require("fs").writeFileSync("started", ""); setInterval(() => {}, 1000)`, "fixture-marker"},
		Hooks: []Hook{{Event: EventStop}},
	}, `
import { existsSync } from "node:fs";
const escape = new AbortController();
const poll = setInterval(() => { if (existsSync(dir + "/started")) { clearInterval(poll); escape.abort(); } }, 5);
await fire("turn_end", answer("done"), { signal: escape.signal });`)

	assert.Empty(t, result, "Escape is not a hook failure")
}
