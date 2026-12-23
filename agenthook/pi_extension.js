import { existsSync } from "node:fs";

// Pi extension API: https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/coding-agent/docs/extensions.md
// Pi reports a handler's thrown error as an extension error and still runs the
// event and its other handlers:
// https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/coding-agent/src/core/extensions/runner.ts#L1089-L1117
// https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/coding-agent/src/core/extensions/runner.ts#L1458-L1466
const replacedSessionReasons = ["new", "resume", "fork"];

const textOf = (content) => {
	if (typeof content === "string") return content;
	return Array.isArray(content) ? content.filter((part) => part.type === "text").map((part) => part.text).join("\n") : "";
};

// Pi calls this once per session runtime and tears the runtime down when
// another session replaces it, so this state belongs to one session.
export default function (pi) {
	// Events wait until the session file exists, so every reported ID resumes
	// with pi --session. Pi writes the file once the session holds a user
	// message, and never with --no-session:
	// https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/coding-agent/src/core/session-manager.ts#L1160-L1189
	let heldStart = null;
	const heldPrompts = [];
	// Whether the turn that just ended already reported Stop, and whether a Stop
	// hook caused the current continuation, which hooks read to avoid a loop.
	let stopReported = false;
	let stopHookActive = false;

	// Pi names no file with --no-session, so nothing would ever flush.
	const persisting = (ctx) => Boolean(ctx.sessionManager.getSessionFile());
	const saved = (ctx) => {
		const file = ctx.sessionManager.getSessionFile();
		return Boolean(file) && existsSync(file);
	};
	const payloadFor = (name, ctx, fields) => {
		const payload = { hook_event_name: name, session_id: ctx.sessionManager.getSessionId(), cwd: ctx.cwd };
		const transcript = ctx.sessionManager.getSessionFile();
		if (transcript) payload.transcript_path = transcript;
		return { ...payload, ...fields };
	};
	const run = (failures, name, payload, options) => runHooks(name, payload, options).catch((error) => failures.push(error.message));

	// Sends held events, oldest first, once the session file exists, and reports
	// whether it does.
	const flush = async (ctx, failures) => {
		if (!saved(ctx)) return false;
		if (heldStart) {
			const start = heldStart;
			heldStart = null;
			await run(failures, "session_start", start);
		}
		for (const prompt of heldPrompts.splice(0)) {
			await run(failures, "before_agent_start", prompt);
		}
		return true;
	};

	// Subagents run Pi in json or print mode with global extensions loaded;
	// only the interactive session is one the user can resume:
	// https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/coding-agent/src/core/extensions/types.ts#L323-L335
	const on = (name, handler) =>
		pi.on(name, async (event, ctx) => {
			// OMP v19.2.1 supplies agent identity; Pi's pinned context does not:
			// https://github.com/can1357/oh-my-pi/blob/v19.2.1/packages/coding-agent/src/extensibility/extensions/types.ts#L891-L893
			// https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/coding-agent/src/core/extensions/types.ts#L325-L335
			if (ctx.mode !== "tui" || ctx.agent?.kind) return;
			const failures = [];
			await handler(event, ctx, failures);
			if (failures.length > 0) throw new Error(failures.join("; "));
		});

	// Runs the commands of an event whose output Pi can act on, and returns their
	// valid responses. Pi blocks the tool when a tool_call handler throws, so a
	// missing or broken command is shown to the user and never thrown:
	// https://github.com/earendil-works/pi/blob/v0.87.0/packages/coding-agent/src/core/extensions/runner.ts
	const decide = async (name, payload, ctx, toolName) => {
		const { responses, failures } = await runHooks(name, payload, { collect: true, signal: ctx.signal, toolName });
		// The user pressed Escape, which is not a hook failure.
		if (ctx.signal?.aborted) return [];
		const event = payload.hook_event_name === "agent_settled" ? "Stop" : name;
		const usable = responses.filter((response) => valid(event, response));
		if (usable.length < responses.length) failures.push(`invalid ${event} response`);
		if (failures.length > 0) ctx.ui?.notify?.(`agenthook ${event}: ${failures.join("; ")}`, "error");
		return usable;
	};
	const onTool = (name, handler) =>
		pi.on(name, async (event, ctx) => {
			if (ctx.mode !== "tui" || ctx.agent?.kind) return;
			const failures = [];
			try {
				if (!(await flush(ctx, failures))) return;
				return await handler(event, ctx);
			} catch (error) {
				failures.push(error.message);
			} finally {
				if (failures.length > 0) ctx.ui?.notify?.(`agenthook: ${failures.join("; ")}`, "error");
			}
		});
	// Pi's tool results carry no hidden context, so context goes to the model as
	// a hidden message once the tools of a turn are done. Without triggerTurn, Pi
	// adds it to the next request instead of queueing it as a turn of its own.
	// Pi 0.84.2 puts a message sent earlier between a tool call and its result:
	// https://github.com/earendil-works/pi/issues/8537
	const heldContext = [];
	const addContext = (responses) => heldContext.push(...responses.map((response) => response.additionalContext).filter(Boolean));
	const sendContext = (ctx) => {
		const content = heldContext.splice(0).join("\n\n");
		if (content && !ctx.signal?.aborted) pi.sendMessage({ customType: "agenthook", content, display: false }, { triggerTurn: false });
	};
	const toolFields = (event) => ({ tool_name: event.toolName, tool_use_id: event.toolCallId, tool_input: event.input });

	// Pi reports startup even when it opens a saved session (pi --session or
	// --continue); a session file that already exists means a resume:
	// https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/coding-agent/src/core/agent-session.ts#L509
	on("session_start", async (event, ctx, failures) => {
		if (!persisting(ctx)) return;
		const reason = event.reason === "startup" && saved(ctx) ? "resume" : event.reason;
		heldStart = payloadFor("session_start", ctx, { reason });
		await flush(ctx, failures);
	});

	// before_agent_start runs before Pi appends the turn's user message, so a
	// first prompt waits for the next event:
	// https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/coding-agent/src/core/agent-session.ts#L2059-L2111
	on("before_agent_start", async (event, ctx, failures) => {
		stopReported = false;
		stopHookActive = false;
		if (!persisting(ctx)) return;
		if (typeof event.prompt === "string" && event.prompt !== "") {
			heldPrompts.push(payloadFor("before_agent_start", ctx, { prompt: event.prompt }));
		}
		await flush(ctx, failures);
	});

	// context fires before each model call. Pi has appended the user message by
	// the first one: extensions see message_end before Pi persists it, and the
	// agent loop awaits that before streaming the response:
	// https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/coding-agent/src/core/agent-session.ts#L1140-L1162
	// https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/agent/src/agent-loop.ts#L117-L124
	// https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/agent/src/agent-loop.ts#L388-L391
	// https://github.com/earendil-works/pi/blob/e37cdc420669e48b4df4bbce0fb2617fc3c71328/packages/coding-agent/src/core/sdk.ts#L436-L440
	on("context", async (_event, ctx, failures) => {
		if (heldStart || heldPrompts.length > 0) await flush(ctx, failures);
	});

	onTool("tool_call", async (event, ctx) => {
		const responses = await decide("PreToolUse", payloadFor("PreToolUse", ctx, toolFields(event)), ctx, event.toolName);
		addContext(responses);
		const denied = responses.find((response) => response.block);
		return denied && { block: true, reason: denied.reason };
	});

	onTool("tool_result", async (event, ctx) => {
		const name = event.isError ? "PostToolUseFailure" : "PostToolUse";
		const result = event.isError
			? { error: textOf(event.content) || "tool failed" }
			: { tool_response: { content: event.content, details: event.details } };
		addContext(await decide(name, payloadFor(name, ctx, { ...toolFields(event), ...result }), ctx, event.toolName));
	});

	// A finished answer is the last point where a Stop hook can ask for more work
	// and Escape still cancels the hook: ctx.signal is unset once the run ends.
	// Pi before 0.87.0 sends no outcome, so Stop then comes from agent_settled
	// and cannot continue the run:
	// https://github.com/earendil-works/pi/blob/v0.87.0/packages/coding-agent/src/core/extensions/types.ts
	onTool("turn_end", async (event, ctx) => {
		sendContext(ctx);
		stopReported = false;
		if (event.outcome !== "completed" || event.toolResults.length > 0 || event.continue || event.context.pendingMessages.length > 0) return;
		const text = textOf(event.message.content);
		const responses = await decide("agent_settled", payloadFor("agent_settled", ctx, {
			stop_hook_active: stopHookActive, ...(text ? { last_assistant_message: text } : {}),
		}), ctx);
		if (ctx.signal?.aborted) return;
		const blocks = responses.filter((response) => response.decision === "block");
		if (blocks.length === 0) {
			stopReported = true;
			return;
		}
		stopHookActive = true;
		const content = blocks.map((response) => response.reason).filter(Boolean).join("\n\n") || "A Stop hook asked you to continue.";
		return { entries: [...event.entries, { type: "custom_message", customType: "agenthook", content, display: false }], continue: true };
	});

	// Runs that end without a finished answer, such as after Escape or an error,
	// still report Stop once nothing more will run. Nothing can act on or cancel
	// this report, so a command that waits for something must not hold Pi.
	on("agent_settled", async (_event, ctx, failures) => {
		const reported = stopReported;
		stopReported = false;
		if ((await flush(ctx, failures)) && !reported) {
			await run(failures, "agent_settled", payloadFor("agent_settled", ctx, { stop_hook_active: stopHookActive }), { budgetMs: 10000 });
		}
	});

	// Report a shutdown only when another session replaces this one; quit and
	// reload keep the session resumable.
	on("session_shutdown", async (event, ctx, failures) => {
		if (!replacedSessionReasons.includes(event.reason) || !(await flush(ctx, failures))) return;
		await run(failures, "session_shutdown", payloadFor("session_shutdown", ctx, { reason: event.reason }));
	});
}
