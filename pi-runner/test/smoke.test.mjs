/**
 * S1-04 pi-runner self-test harness: black-box smoke tests against the built
 * `pi-runner/dist/index.js`, speaking the v=1 JSONL protocol over stdin/stdout
 * with a local fake ModelProxy (no internet, no real model, no real API key).
 *
 * Run from `pi-runner/`:
 *   npm run build && node --test test/smoke.test.mjs
 *
 * The runner's wire format (Anthropic Messages or OpenAI Chat Completions) is
 * auto-detected from the model request path; both are exercised transparently.
 * Cancel stop_reason acceptance is configurable via
 * PI_RUNNER_CANCEL_STOP_REASONS (comma separated, default
 * "cancelled,aborted,canceled"); the canonical value in src/protocol.ts is
 * "cancelled" and any deviation is reported as a diagnostic instead of hidden.
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import { performance } from "node:perf_hooks";
import {
  FakeModel,
  getAssistantToolCalls,
  getAuthHeaders,
  getSystemText,
  getToolNames,
  getToolResults,
} from "./helpers/fake-model.mjs";
import {
  RUNNER_ENTRY,
  assertRunnerBuilt,
  createTestSession,
  startRunner,
  waitForFile,
} from "./helpers/runner.mjs";

assertRunnerBuilt(RUNNER_ENTRY);

const ALLOWED_TOOLS = ["read_code_slice", "get_callers", "search_code"];
const BUILTIN_TOOL_NAMES = ["read", "bash", "edit", "write", "grep", "find", "ls", "powershell"];
const SYSTEM_PROMPT = "YUANJIAN-SYSTEM-PROMPT-MARKER: read-only audit; never modify files.";
const PROXY_TOKEN = "test-token";
const MODEL_ID = "claude-sonnet-4";
const TOOL_CALL_ID = "tc_smoke_1"; // tool_use id the fake model emits
const TOOL_CALL_NAME = "read_code_slice";
const TOOL_CALL_ARGS = { path: "src/parser.c", start_line: 1, end_line: 120 };
const TOOL_RESULT_CONTENT = "FILE-CONTENT-OK";

// Fake "real" provider keys handed to the runner process: a correct runner
// must ignore them and send only its placeholder credential to the proxy.
const FAKE_REAL_KEYS = {
  ANTHROPIC_API_KEY: "sk-ant-REALKEY-SHOULD-NOT-LEAK-0123456789",
  OPENAI_API_KEY: "sk-REALKEY-SHOULD-NOT-LEAK-0123456789",
};

const CANCEL_STOP_REASONS = (process.env.PI_RUNNER_CANCEL_STOP_REASONS ?? "cancelled,aborted,canceled")
  .split(",")
  .map((value) => value.trim())
  .filter((value) => value.length > 0);
const CANONICAL_CANCEL_STOP_REASON = "cancelled"; // see TurnStopReason in src/protocol.ts

const delay = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

async function waitUntil(predicate, { timeoutMs = 3000, intervalMs = 25 } = {}) {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    if (predicate()) return true;
    if (Date.now() > deadline) return false;
    await delay(intervalMs);
  }
}

function withTimeout(promise, timeoutMs, label) {
  let timer = null;
  return Promise.race([
    promise.finally(() => clearTimeout(timer)),
    new Promise((_, reject) => {
      timer = setTimeout(() => reject(new Error(`timed out after ${timeoutMs}ms ${label}`)), timeoutMs);
    }),
  ]);
}

function initFrame({ session, proxyUrl, reqId = "r_init", allowedTools = ALLOWED_TOOLS }) {
  return {
    v: 1,
    type: "init",
    req_id: reqId,
    session_id: "sess_01",
    pi_session_file: session.sessionFile,
    role: "hunter",
    model: MODEL_ID,
    proxy_url: `${proxyUrl}/v1/${PROXY_TOKEN}`,
    allowed_tools: [...allowedTools],
    system_prompt: SYSTEM_PROMPT,
  };
}

function promptFrame(reqId, text, maxTurns = 15) {
  return { v: 1, type: "prompt", req_id: reqId, text, max_turns: maxTurns };
}

function sessionEnv(session, extra = {}) {
  return { ...extra, YUANJIAN_SESSION_DIR: session.sessionDir };
}

function listDir(dir) {
  try {
    return fs.readdirSync(dir);
  } catch {
    return [];
  }
}

function assertAlive(runner, when) {
  const detail = `\n--- process ---\n${runner.describeProcess()}\n--- frames ---\n${runner.describeFrames()}\n--- stderr (tail) ---\n${runner.stderrTail()}`;
  assert.equal(runner.closed, false, `runner must stay alive ${when}${detail}`);
  assert.equal(runner.exitInfo, null, `runner must not exit ${when}${detail}`);
}

/** Send shutdown; assert clean exit 0 within `budgetMs` (contract: 1s). */
async function shutdownAndAssert(runner, { reqId = "r_shutdown", budgetMs = 1000 } = {}) {
  const started = performance.now();
  await runner.send({ v: 1, type: "shutdown", req_id: reqId });
  const exit = await runner.waitForExit(5000);
  const elapsedMs = exit.exitedAt - started;
  runner.assertNoNoise();
  const detail = `\n--- process ---\n${runner.describeProcess()}\n--- frames ---\n${runner.describeFrames()}\n--- stderr (tail) ---\n${runner.stderrTail()}`;
  assert.equal(exit.signal, null, `shutdown must exit cleanly (no signal), got signal=${exit.signal}${detail}`);
  assert.equal(exit.code, 0, `shutdown must exit with code 0, got code=${exit.code}${detail}`);
  assert.ok(elapsedMs <= budgetMs, `shutdown must exit within ${budgetMs}ms, took ${elapsedMs.toFixed(1)}ms${detail}`);
  return { exit, elapsedMs };
}

/** Close stdin without shutdown; assert clean exit 0 within `budgetMs` (contract: 1s). */
async function closeStdinAndAssertExit(runner, { budgetMs = 1000 } = {}) {
  const started = performance.now();
  runner.closeStdin();
  const exit = await runner.waitForExit(5000);
  const elapsedMs = exit.exitedAt - started;
  runner.assertNoNoise();
  const detail = `\n--- process ---\n${runner.describeProcess()}\n--- frames ---\n${runner.describeFrames()}\n--- stderr (tail) ---\n${runner.stderrTail()}`;
  assert.equal(exit.signal, null, `stdin EOF must exit cleanly (no signal), got signal=${exit.signal}${detail}`);
  assert.equal(exit.code, 0, `stdin EOF must exit with code 0, got code=${exit.code}${detail}`);
  assert.ok(elapsedMs <= budgetMs, `stdin EOF must exit within ${budgetMs}ms, took ${elapsedMs.toFixed(1)}ms${detail}`);
  return { exit, elapsedMs };
}

/** Wait for a frame matching `predicate`, failing fast on any error frame. */
async function waitForNonErrorFrame(runner, predicate, { timeoutMs = 20000, label = "frame" } = {}) {
  const frame = await runner.waitForFrame((candidate, index) => predicate(candidate, index) || candidate.type === "error", {
    timeoutMs,
    label,
  });
  if (frame.type === "error") {
    assert.fail(
      `runner emitted error frame while waiting for ${label}: ${JSON.stringify(frame)}\n--- frames ---\n${runner.describeFrames()}\n--- stderr (tail) ---\n${runner.stderrTail()}`,
    );
  }
  return frame;
}

function assertPlaceholderAuth(request, diagnostic) {
  const auth = getAuthHeaders(request.headers);
  const entries = Object.entries(auth);
  assert.ok(
    entries.length > 0,
    `model request carried no auth header; headers=${JSON.stringify(request.headers)}`,
  );
  for (const [name, value] of entries) {
    assert.ok(
      !/REALKEY|SHOULD-NOT-LEAK/.test(value),
      `runner leaked a real-looking provider key in ${name}: ${value}`,
    );
    assert.ok(
      !/^sk-(ant-|proj-|live-)?[A-Za-z0-9_-]{20,}$/.test(value),
      `${name} looks like a real provider key, not a placeholder: ${value}`,
    );
    assert.match(
      value,
      /placeholder|yj-|yuanjian|test|dummy|fake|local|pi-runner|unused|no-key|not-a-real|invalid|none/i,
      `${name} is not an obvious placeholder credential: ${value}`,
    );
  }
  diagnostic?.(`placeholder auth headers: ${JSON.stringify(auth)}`);
}

function assertProxyRequest(request, diagnostic) {
  assert.equal(request.method, "POST", `model request must be POST, got ${request.method}`);
  assert.ok(
    request.path.startsWith(`/v1/${PROXY_TOKEN}/`),
    `model request must target the proxy_url base /v1/${PROXY_TOKEN}/..., got path=${request.path} url=${request.url}`,
  );
  assert.ok(
    /\/messages$/.test(request.path) || /\/chat\/completions$/.test(request.path),
    `model request path must end with /messages or /chat/completions, got ${request.path}`,
  );
  diagnostic?.(`model request: ${request.method} ${request.url} wire=${request.wire} model=${JSON.stringify(request.body?.model)}`);
  assertPlaceholderAuth(request, diagnostic);
}

function assertToolsIsolation(request, allowedTools = ALLOWED_TOOLS) {
  const names = getToolNames(request.body, request.wire);
  assert.deepEqual(
    [...names].sort(),
    [...allowedTools].sort(),
    `model request tools must be exactly the allowed proxy tools; got ${JSON.stringify(names)} (wire=${request.wire})`,
  );
  for (const builtin of BUILTIN_TOOL_NAMES) {
    assert.ok(
      !names.includes(builtin),
      `builtin tool "${builtin}" leaked into the model request tools: ${JSON.stringify(names)}`,
    );
  }
  return names;
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

test("startup: first stdout line is a valid ready frame; shutdown exits 0 within 1s", { timeout: 30000 }, async (t) => {
  const session = createTestSession("pi-runner-startup-");
  const runner = startRunner({ env: sessionEnv(session) });
  try {
    const ready = await runner.waitForFrame(() => true, { timeoutMs: 20000, label: "first stdout frame" });
    t.diagnostic(`first frame: ${JSON.stringify(ready)} (spawned pid ${runner.childPid})`);
    assert.equal(ready.v, 1, `ready frame must carry v:1; got ${JSON.stringify(ready)}`);
    assert.equal(ready.type, "ready", `first stdout frame must be type "ready"; got ${JSON.stringify(ready)}`);
    assert.equal(ready.sdk_version, "1.10.0", `ready.sdk_version must be "1.10.0"; got ${JSON.stringify(ready.sdk_version)}`);
    assert.ok(
      typeof ready.pid === "number" && Number.isInteger(ready.pid) && ready.pid > 0,
      `ready.pid must be a positive integer; got ${JSON.stringify(ready.pid)}`,
    );
    assert.equal(runner.frames[0], ready, "ready must be the first parsed stdout frame");
    if (ready.pid !== runner.childPid) {
      t.diagnostic(`NOTE: ready.pid=${ready.pid} differs from spawned process pid=${runner.childPid}`);
    }

    // Give the runner a moment: no other frame or non-protocol line may appear before input.
    await delay(150);
    runner.assertNoNoise();
    assert.equal(
      runner.frames.length,
      1,
      `stdout must stay silent after ready until input; got frames: ${JSON.stringify(runner.frames)}`,
    );

    const { elapsedMs } = await shutdownAndAssert(runner);
    t.diagnostic(`shutdown exit 0 in ${elapsedMs.toFixed(1)}ms; total frames=${runner.frames.length}`);
  } finally {
    await runner.dispose();
    session.cleanup();
  }
});

test("init + tools isolation + full tool roundtrip", { timeout: 45000 }, async (t) => {
  const model = new FakeModel({
    script: [
      {
        text: "Let me inspect the parser.",
        toolCall: { name: TOOL_CALL_NAME, args: TOOL_CALL_ARGS, id: TOOL_CALL_ID },
      },
      { text: "FINAL: parser slice looks safe." },
    ],
  });
  const session = createTestSession("pi-runner-roundtrip-");
  const runner = startRunner({ env: sessionEnv(session, FAKE_REAL_KEYS) });
  try {
    await model.start();
    await runner.waitForReady({ timeoutMs: 20000 });
    const initReqId = "r_init_1";
    const promptReqId = "r_prompt_1";
    const promptText = "Inspect src/parser.c lines 1-120 with read_code_slice.";
    await runner.send(initFrame({ session, proxyUrl: model.url, reqId: initReqId }));
    await runner.send(promptFrame(promptReqId, promptText, 15));

    // -- first model response: text delta(s), then tool_call -----------------
    const callFrame = await waitForNonErrorFrame(runner, (frame) => frame.type === "tool_call", {
      timeoutMs: 20000,
      label: "tool_call frame",
    });
    const callIndex = runner.frames.indexOf(callFrame);
    const firstDeltas = runner.frames.slice(0, callIndex).filter((frame) => frame.type === "text_delta");
    assert.ok(
      firstDeltas.length >= 1,
      `expected text_delta frame(s) before tool_call; frames:\n${runner.describeFrames()}`,
    );
    for (const delta of firstDeltas) {
      assert.equal(delta.req_id, promptReqId, `text_delta.req_id must be the prompt req_id; got ${JSON.stringify(delta)}`);
      assert.equal(typeof delta.delta, "string", `text_delta.delta must be a string; got ${JSON.stringify(delta)}`);
    }
    assert.ok(
      firstDeltas
        .map((frame) => frame.delta)
        .join("")
        .includes("Let me inspect the parser."),
      `streamed text must reach the Go side; deltas=${JSON.stringify(firstDeltas)}`,
    );
    assert.equal(callFrame.req_id, promptReqId, `tool_call.req_id must be the prompt req_id; got ${JSON.stringify(callFrame)}`);
    assert.equal(callFrame.tool, TOOL_CALL_NAME, `tool_call.tool must be "${TOOL_CALL_NAME}"; got ${JSON.stringify(callFrame)}`);
    assert.deepEqual(callFrame.args, TOOL_CALL_ARGS, `tool_call.args must be the decoded model args; got ${JSON.stringify(callFrame.args)}`);
    assert.ok(
      typeof callFrame.call_id === "string" && callFrame.call_id.length > 0,
      `tool_call.call_id must be a non-empty string; got ${JSON.stringify(callFrame.call_id)}`,
    );
    if (callFrame.call_id !== TOOL_CALL_ID) {
      t.diagnostic(`NOTE: runner mapped tool_call.call_id=${JSON.stringify(callFrame.call_id)} (model tool_use id ${JSON.stringify(TOOL_CALL_ID)})`);
    }
    t.diagnostic(`tool_call frame: ${JSON.stringify(callFrame)}`);

    // -- Go answers with the tool result; agent loop must continue -----------
    await runner.send({
      v: 1,
      type: "tool_result",
      call_id: callFrame.call_id,
      ok: true,
      content: TOOL_RESULT_CONTENT,
      artifact_id: "art_smoke_1",
      truncated: false,
    });

    await model.waitForRequests(2, { timeoutMs: 20000 });
    const [firstRequest, secondRequest] = model.requests;
    t.diagnostic(`model wire=${firstRequest.wire}; request paths=${model.requests.map((request) => request.path).join(", ")}`);

    // -- first model request: proxy wiring, placeholder auth, tool isolation --
    assertProxyRequest(firstRequest, (message) => t.diagnostic(message));
    const toolNames = assertToolsIsolation(firstRequest);
    t.diagnostic(`model tools: ${JSON.stringify(toolNames)}`);
    const systemText = getSystemText(firstRequest.body, firstRequest.wire);
    assert.ok(
      systemText.includes(SYSTEM_PROMPT),
      `init.system_prompt must reach the model; captured system text (first 300 chars): ${JSON.stringify(systemText.slice(0, 300))}`,
    );
    assert.ok(
      JSON.stringify(firstRequest.body.messages).includes(promptText),
      `prompt text must appear in the first model request messages; messages=${JSON.stringify(firstRequest.body.messages).slice(0, 1500)}`,
    );

    // -- second model request: transcript carries assistant call + tool result -
    const secondResults = getToolResults(secondRequest.body, secondRequest.wire);
    assert.ok(
      secondResults.length >= 1,
      `second model request must contain the tool result; messages=${JSON.stringify(secondRequest.body.messages).slice(0, 1500)}`,
    );
    const matchingResults = secondResults.filter((result) => result.contentText.includes(TOOL_RESULT_CONTENT));
    assert.ok(
      matchingResults.length >= 1,
      `second model request must carry the Go tool_result content "${TOOL_RESULT_CONTENT}"; got ${JSON.stringify(secondResults)}`,
    );
    assert.equal(
      matchingResults[0].callId,
      TOOL_CALL_ID,
      `tool result in the model transcript must reference the model's tool_use id "${TOOL_CALL_ID}"; got ${JSON.stringify(secondResults)}`,
    );
    const assistantCalls = getAssistantToolCalls(secondRequest.body, secondRequest.wire);
    assert.ok(
      assistantCalls.some((call) => call.id === TOOL_CALL_ID && call.name === TOOL_CALL_NAME),
      `second model request must carry the assistant tool call; got ${JSON.stringify(assistantCalls)}`,
    );

    // -- final response and turn_end -----------------------------------------
    const turnEnd = await waitForNonErrorFrame(
      runner,
      (frame) => frame.type === "turn_end" && frame.req_id === promptReqId,
      { timeoutMs: 20000, label: "turn_end frame" },
    );
    const afterCallDeltas = runner.frames.filter((frame, index) => index > callIndex && frame.type === "text_delta");
    assert.ok(
      afterCallDeltas.length >= 1,
      `expected final text_delta frame(s) after the tool roundtrip; frames:\n${runner.describeFrames()}`,
    );
    for (const delta of afterCallDeltas) {
      assert.equal(delta.req_id, promptReqId, `final text_delta.req_id must be the prompt req_id; got ${JSON.stringify(delta)}`);
    }
    assert.ok(
      afterCallDeltas
        .map((frame) => frame.delta)
        .join("")
        .includes("FINAL: parser slice looks safe."),
      `final streamed text must reach the Go side; deltas=${JSON.stringify(afterCallDeltas)}`,
    );
    const errors = runner.frames.filter((frame) => frame.type === "error");
    assert.equal(errors.length, 0, `unexpected error frame(s): ${JSON.stringify(errors)}`);

    assert.equal(
      turnEnd.stop_reason,
      "end_turn",
      `turn_end.stop_reason must be "end_turn" for a completed turn; got ${JSON.stringify(turnEnd.stop_reason)}; frames:\n${runner.describeFrames()}`,
    );
    const usage = turnEnd.usage;
    assert.ok(usage !== null && typeof usage === "object", `turn_end.usage must be an object; got ${JSON.stringify(turnEnd)}`);
    for (const key of ["input_tokens", "cached_tokens", "output_tokens"]) {
      assert.ok(
        Number.isInteger(usage[key]) && usage[key] >= 0,
        `turn_end.usage.${key} must be a non-negative integer; got ${JSON.stringify(usage)}`,
      );
    }
    assert.ok(usage.input_tokens > 0, `turn_end.usage.input_tokens must be > 0; got ${JSON.stringify(usage)}`);
    assert.ok(usage.output_tokens > 0, `turn_end.usage.output_tokens must be > 0; got ${JSON.stringify(usage)}`);
    assert.ok(
      usage.cached_tokens > 0,
      `turn_end.usage.cached_tokens must reflect cache reads reported by the model (fake sent 1800); got ${JSON.stringify(usage)}`,
    );
    t.diagnostic(`turn_end frame: ${JSON.stringify(turnEnd)}`);

    // -- session file persisted after the turn --------------------------------
    const stat = await waitForFile(session.sessionFile, { timeoutMs: 5000 });
    assert.ok(
      stat,
      `session file ${session.sessionFile} must exist and be non-empty after the turn; session dir contents=${JSON.stringify(listDir(path.dirname(session.sessionFile)))}`,
    );
    t.diagnostic(`session file: ${session.sessionFile} (${stat.size} bytes)`);

    const { elapsedMs } = await shutdownAndAssert(runner);
    t.diagnostic(`frame sequence: ${runner.frames.map((frame) => frame.type).join(" -> ")}; exit 0 in ${elapsedMs.toFixed(1)}ms`);
  } finally {
    await runner.dispose();
    await model.close();
    session.cleanup();
  }
});

test("session resume: second runner sees the earlier turn's history", { timeout: 60000 }, async (t) => {
  const firstPrompt = "Remember marker FIRST-PROMPT-MARKER-XYZZY for the next turn.";
  const firstAnswer = "FIRST-TURN-ANSWER-ALPHA: acknowledged FIRST-PROMPT-MARKER-XYZZY.";
  const secondPrompt = "Which marker did I ask you to remember?";
  const secondAnswer = "SECOND-TURN-ANSWER-BETA: FIRST-PROMPT-MARKER-XYZZY.";
  const model = new FakeModel({ script: [{ text: firstAnswer }, { text: secondAnswer }] });
  const session = createTestSession("pi-runner-resume-");
  const runner1 = startRunner({ env: sessionEnv(session) });
  let runner2 = null;
  try {
    await model.start();

    // -- process 1: complete one text-only turn ------------------------------
    await runner1.waitForReady({ timeoutMs: 20000 });
    await runner1.send(initFrame({ session, proxyUrl: model.url, reqId: "r_init_a" }));
    await runner1.send(promptFrame("r_prompt_a", firstPrompt, 15));
    const turnEnd1 = await waitForNonErrorFrame(
      runner1,
      (frame) => frame.type === "turn_end" && frame.req_id === "r_prompt_a",
      { timeoutMs: 20000, label: "first turn_end" },
    );
    assert.equal(turnEnd1.stop_reason, "end_turn", `first turn must end with "end_turn"; got ${JSON.stringify(turnEnd1)}`);
    const firstStreamed = runner1.frames
      .filter((frame) => frame.type === "text_delta")
      .map((frame) => frame.delta)
      .join("");
    assert.ok(firstStreamed.includes("FIRST-TURN-ANSWER-ALPHA"), `first answer must stream to Go; got ${JSON.stringify(firstStreamed)}`);
    const stat = await waitForFile(session.sessionFile, { timeoutMs: 5000 });
    assert.ok(stat, `session file ${session.sessionFile} must exist after the first turn; dir=${JSON.stringify(listDir(path.dirname(session.sessionFile)))}`);
    const firstShutdown = await shutdownAndAssert(runner1, { reqId: "r_shutdown_a" });
    t.diagnostic(`turn 1: exit 0 in ${firstShutdown.elapsedMs.toFixed(1)}ms; session file ${stat.size} bytes`);

    // -- process 2: same pi_session_file, resume and ask about turn 1 --------
    runner2 = startRunner({ env: sessionEnv(session) });
    await runner2.waitForReady({ timeoutMs: 20000 });
    await runner2.send(initFrame({ session, proxyUrl: model.url, reqId: "r_init_b" }));
    await runner2.send(promptFrame("r_prompt_b", secondPrompt, 15));
    const turnEnd2 = await waitForNonErrorFrame(
      runner2,
      (frame) => frame.type === "turn_end" && frame.req_id === "r_prompt_b",
      { timeoutMs: 20000, label: "second turn_end" },
    );
    assert.equal(turnEnd2.stop_reason, "end_turn", `second turn must end with "end_turn"; got ${JSON.stringify(turnEnd2)}`);

    await model.waitForRequests(2, { timeoutMs: 20000 });
    const resumedRequest = model.requests[1];
    const transcript = JSON.stringify(resumedRequest.body.messages);
    assert.ok(
      transcript.includes("FIRST-PROMPT-MARKER-XYZZY"),
      `resumed model request messages must include the earlier user prompt; transcript=${transcript.slice(0, 2000)}`,
    );
    assert.ok(
      transcript.includes("FIRST-TURN-ANSWER-ALPHA"),
      `resumed model request messages must include the earlier assistant answer; transcript=${transcript.slice(0, 2000)}`,
    );
    assert.ok(
      transcript.includes(secondPrompt),
      `resumed model request messages must include the new prompt; transcript=${transcript.slice(0, 2000)}`,
    );
    assertToolsIsolation(resumedRequest);
    t.diagnostic(`resumed request messages (first 700 chars): ${transcript.slice(0, 700)}`);

    const secondShutdown = await shutdownAndAssert(runner2, { reqId: "r_shutdown_b" });
    t.diagnostic(`resume: exit 0 in ${secondShutdown.elapsedMs.toFixed(1)}ms; requests=${model.requests.length}`);
  } finally {
    if (runner2 !== null) await runner2.dispose();
    await runner1.dispose();
    await model.close();
    session.cleanup();
  }
});

test("stdin EOF exits 0 within 1s without a shutdown frame", { timeout: 40000 }, async (t) => {
  // Case A: EOF with no input at all.
  {
    const session = createTestSession("pi-runner-eof-empty-");
    const runner = startRunner({ env: sessionEnv(session) });
    try {
      const ready = await runner.waitForFrame(() => true, { timeoutMs: 20000, label: "ready frame" });
      assert.equal(ready.type, "ready", `first frame must be ready; got ${JSON.stringify(ready)}`);
      await delay(150);
      const { elapsedMs } = await closeStdinAndAssertExit(runner);
      t.diagnostic(`EOF (no frames): exit 0 in ${elapsedMs.toFixed(1)}ms`);
    } finally {
      await runner.dispose();
      session.cleanup();
    }
  }

  // Case B: EOF right after init (init must not keep the process alive).
  {
    const session = createTestSession("pi-runner-eof-init-");
    const runner = startRunner({ env: sessionEnv(session) });
    try {
      const ready = await runner.waitForFrame(() => true, { timeoutMs: 20000, label: "ready frame" });
      assert.equal(ready.type, "ready", `first frame must be ready; got ${JSON.stringify(ready)}`);
      await runner.send(initFrame({ session, proxyUrl: "http://127.0.0.1:9", reqId: "r_init_eof" }));
      // Wait for init to take effect without requiring it to persist the file.
      await waitForFile(session.sessionFile, { timeoutMs: 1500 });
      await delay(100);
      const { elapsedMs } = await closeStdinAndAssertExit(runner);
      t.diagnostic(`EOF (after init): exit 0 in ${elapsedMs.toFixed(1)}ms; frames=${runner.frames.map((frame) => frame.type).join(" -> ")}`);
    } finally {
      await runner.dispose();
      session.cleanup();
    }
  }
});

test("malformed JSON and oversize lines emit structured errors and keep the runner alive", { timeout: 45000 }, async (t) => {
  const session = createTestSession("pi-runner-invalid-");
  const runner = startRunner({ env: sessionEnv(session) });
  try {
    const ready = await runner.waitForFrame(() => true, { timeoutMs: 20000, label: "ready frame" });
    assert.equal(ready.type, "ready", `first frame must be ready; got ${JSON.stringify(ready)}`);

    // -- malformed JSON line --------------------------------------------------
    await runner.sendRaw("{not json");
    const badJson = await runner.waitForFrame((frame) => frame.type === "error", {
      timeoutMs: 5000,
      label: "INVALID_JSON error frame",
    });
    assert.equal(badJson.v, 1, `error frame must carry v:1; got ${JSON.stringify(badJson)}`);
    assert.equal(badJson.code, "INVALID_JSON", `malformed JSON must map to code "INVALID_JSON"; got ${JSON.stringify(badJson)}`);
    assert.equal(badJson.req_id, null, `malformed JSON error must carry req_id:null; got ${JSON.stringify(badJson)}`);
    assert.ok(typeof badJson.message === "string" && badJson.message.length > 0, `error.message must be a non-empty string; got ${JSON.stringify(badJson)}`);
    const badJsonIndex = runner.frames.indexOf(badJson);
    t.diagnostic(`malformed error frame: ${JSON.stringify(badJson)}`);
    assertAlive(runner, "after malformed JSON");
    await delay(100);
    assertAlive(runner, "100ms after malformed JSON");

    // -- oversize line (> 4 MiB, unparseable raw bytes) -----------------------
    const oversize = "x".repeat(4 * 1024 * 1024 + 1024);
    await withTimeout(runner.sendRaw(oversize), 15000, "writing the >4 MiB line to runner stdin");
    const tooLarge = await runner.waitForFrame((frame, index) => index > badJsonIndex && frame.type === "error", {
      timeoutMs: 15000,
      label: "FRAME_TOO_LARGE error frame",
    });
    assert.equal(tooLarge.v, 1, `error frame must carry v:1; got ${JSON.stringify(tooLarge)}`);
    assert.equal(tooLarge.code, "FRAME_TOO_LARGE", `line > 4 MiB must map to code "FRAME_TOO_LARGE"; got ${JSON.stringify(tooLarge)}`);
    assert.equal(tooLarge.req_id, null, `oversize line error must carry req_id:null; got ${JSON.stringify(tooLarge)}`);
    assert.ok(
      typeof tooLarge.message === "string" && tooLarge.message.length > 0,
      `error.message must be a non-empty string; got ${JSON.stringify(tooLarge)}`,
    );
    t.diagnostic(`oversize error frame: ${JSON.stringify(tooLarge)}`);
    assertAlive(runner, "after oversize line");
    await delay(100);
    assertAlive(runner, "100ms after oversize line");

    // -- the process still speaks the protocol: shutdown exits 0 within 1s ----
    const { elapsedMs } = await shutdownAndAssert(runner);
    t.diagnostic(`alive after both errors; shutdown exit 0 in ${elapsedMs.toFixed(1)}ms; frame sequence: ${runner.frames.map((frame) => frame.type).join(" -> ")}`);
  } finally {
    await runner.dispose();
    session.cleanup();
  }
});

test("cancel aborts the in-flight turn and the runner still shuts down cleanly", { timeout: 45000 }, async (t) => {
  const model = new FakeModel({ script: [{ hang: true, text: "PARTIAL-BEFORE-CANCEL" }] });
  const session = createTestSession("pi-runner-cancel-");
  const runner = startRunner({ env: sessionEnv(session) });
  try {
    await model.start();
    await runner.waitForReady({ timeoutMs: 20000 });
    const promptReqId = "r_prompt_cancel";
    const cancelReqId = "r_cancel_1";
    await runner.send(initFrame({ session, proxyUrl: model.url, reqId: "r_init_cancel" }));
    await runner.send(promptFrame(promptReqId, "Stream slowly so this turn can be cancelled.", 15));

    // Wait until the fake model is hanging mid-response.
    const partial = await waitForNonErrorFrame(
      runner,
      (frame) => frame.type === "text_delta" && frame.req_id === promptReqId,
      { timeoutMs: 20000, label: "partial text_delta before cancel" },
    );
    assert.equal(partial.req_id, promptReqId);
    await model.waitForRequests(1, { timeoutMs: 10000 });
    const streamedBeforeCancel = runner.frames
      .filter((frame) => frame.type === "text_delta" && frame.req_id === promptReqId)
      .map((frame) => frame.delta)
      .join("");
    assert.ok(
      streamedBeforeCancel.includes("PARTIAL-BEFORE-CANCEL"),
      `expected partial text before cancel; got ${JSON.stringify(streamedBeforeCancel)}`,
    );
    assert.equal(
      runner.frames.some((frame) => frame.type === "turn_end"),
      false,
      `turn must still be running before cancel; frames:\n${runner.describeFrames()}`,
    );

    // -- cancel the running turn ----------------------------------------------
    const cancelStartIndex = runner.frames.length;
    const cancelSentAt = performance.now();
    await runner.send({ v: 1, type: "cancel", req_id: cancelReqId });
    const endFrame = await runner.waitForFrame(
      (frame, index) => index >= cancelStartIndex && (frame.type === "turn_end" || frame.type === "error"),
      { timeoutMs: 8000, label: "turn end after cancel (turn_end or error)" },
    );
    const cancelLatencyMs = performance.now() - cancelSentAt;
    t.diagnostic(`cancel -> ${JSON.stringify(endFrame)} after ${cancelLatencyMs.toFixed(1)}ms`);

    if (endFrame.type === "turn_end") {
      assert.ok(
        CANCEL_STOP_REASONS.includes(endFrame.stop_reason),
        `cancel: turn_end.stop_reason must be one of ${JSON.stringify(CANCEL_STOP_REASONS)}; got ${JSON.stringify(endFrame.stop_reason)} (set PI_RUNNER_CANCEL_STOP_REASONS to adjust acceptance)`,
      );
      if (endFrame.stop_reason !== CANONICAL_CANCEL_STOP_REASON) {
        t.diagnostic(
          `NOTE: cancel stop_reason is ${JSON.stringify(endFrame.stop_reason)}; src/protocol.ts declares ${JSON.stringify(CANONICAL_CANCEL_STOP_REASON)}`,
        );
      }
      assert.equal(
        endFrame.req_id,
        promptReqId,
        `cancel turn_end must belong to the cancelled prompt req_id "${promptReqId}"; got ${JSON.stringify(endFrame.req_id)}`,
      );
      if (endFrame.usage !== undefined && endFrame.usage !== null) {
        assert.equal(typeof endFrame.usage, "object", `cancel turn_end.usage must be an object when present; got ${JSON.stringify(endFrame.usage)}`);
        for (const key of ["input_tokens", "cached_tokens", "output_tokens"]) {
          if (endFrame.usage[key] !== undefined) {
            assert.ok(
              typeof endFrame.usage[key] === "number" && endFrame.usage[key] >= 0,
              `cancel turn_end.usage.${key} must be a non-negative number when present; got ${JSON.stringify(endFrame.usage)}`,
            );
          }
        }
      }
      const errors = runner.frames.filter((frame) => frame.type === "error");
      assert.equal(errors.length, 0, `unexpected error frame(s) on cancel: ${JSON.stringify(errors)}`);
    } else {
      // The contract permits either a cancelled turn_end or an error frame; record which.
      t.diagnostic(
        `NOTE: cancel ended the turn with an error frame instead of turn_end: code=${JSON.stringify(endFrame.code)} req_id=${JSON.stringify(endFrame.req_id)}`,
      );
      assert.ok(
        [promptReqId, cancelReqId, null].includes(endFrame.req_id),
        `cancel error frame req_id should reference the prompt/cancel or be null; got ${JSON.stringify(endFrame.req_id)}`,
      );
    }

    // -- cancel must actually abort the in-flight model request ---------------
    const aborted = await waitUntil(() => model.abortedCount >= 1, { timeoutMs: 3000 });
    assert.ok(
      aborted,
      `cancel must abort the in-flight model HTTP request; fake model saw ${model.abortedCount} abort(s), requests=${JSON.stringify(model.requests.map((request) => ({ aborted: request.aborted, path: request.path })))}`,
    );

    // -- shutdown still exits 0 within 1s --------------------------------------
    const { elapsedMs } = await shutdownAndAssert(runner);
    t.diagnostic(`after cancel: shutdown exit 0 in ${elapsedMs.toFixed(1)}ms; frames: ${runner.frames.map((frame) => frame.type).join(" -> ")}`);
  } finally {
    await runner.dispose();
    await model.close();
    session.cleanup();
  }
});

test("init with allowed_tools: [] either exposes no tools or fails cleanly", { timeout: 40000 }, async (t) => {
  const model = new FakeModel({ script: [{ text: "NO-TOOLS-RESPONSE-OK" }] });
  const session = createTestSession("pi-runner-notools-");
  const runner = startRunner({ env: sessionEnv(session) });
  try {
    await model.start();
    await runner.waitForReady({ timeoutMs: 20000 });
    const initReqId = "r_init_notools";
    const promptReqId = "r_prompt_notools";
    await runner.send(initFrame({ session, proxyUrl: model.url, reqId: initReqId, allowedTools: [] }));
    await runner.send(promptFrame(promptReqId, "Reply with a short greeting; no tools are allowed.", 15));

    const outcome = await runner.waitForFrame(
      (frame) => (frame.type === "turn_end" && frame.req_id === promptReqId) || frame.type === "error",
      { timeoutMs: 20000, label: "no-tools outcome (turn_end or error)" },
    );
    if (outcome.type === "error") {
      assert.equal(typeof outcome.code, "string", `error.code must be a string; got ${JSON.stringify(outcome)}`);
      assert.ok(
        [initReqId, promptReqId, null].includes(outcome.req_id),
        `empty allowed_tools error should reference init/prompt or null; got ${JSON.stringify(outcome)}`,
      );
      assertAlive(runner, "after rejecting allowed_tools: []");
      t.diagnostic(`empty allowed_tools rejected with a structured error: ${JSON.stringify(outcome)}`);
    } else {
      assert.equal(
        outcome.stop_reason,
        "end_turn",
        `empty allowed_tools turn must end with "end_turn"; got ${JSON.stringify(outcome)}`,
      );
      await model.waitForRequests(1, { timeoutMs: 10000 });
      const request = model.requests[0];
      const names = getToolNames(request.body, request.wire);
      assert.deepEqual(
        names,
        [],
        `allowed_tools: [] must advertise no tools to the model; got ${JSON.stringify(names)} (wire=${request.wire})`,
      );
      for (const builtin of BUILTIN_TOOL_NAMES) {
        assert.ok(!names.includes(builtin), `builtin tool "${builtin}" must not be exposed when allowed_tools is empty`);
      }
      const streamed = runner.frames
        .filter((frame) => frame.type === "text_delta")
        .map((frame) => frame.delta)
        .join("");
      assert.ok(streamed.includes("NO-TOOLS-RESPONSE-OK"), `expected no-tools answer to stream; got ${JSON.stringify(streamed)}`);
      t.diagnostic(`empty allowed_tools accepted; model request advertised tools=${JSON.stringify(names)}`);
    }

    const { elapsedMs } = await shutdownAndAssert(runner);
    t.diagnostic(`no-tools scenario: shutdown exit 0 in ${elapsedMs.toFixed(1)}ms`);
  } finally {
    await runner.dispose();
    await model.close();
    session.cleanup();
  }
});
