/**
 * S1-04 self-test: black-box protocol tests against the built runner
 * (`node dist/index.js`) with a local scripted model. No network, no real key.
 *
 * Run from pi-runner/: npm run build && npm test
 */
import { test } from "node:test";
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { fileURLToPath, pathToFileURL } from "node:url";
import { MAX_FRAME_BYTES, type InitFrame, type PromptFrame, type ReadyFrame } from "../src/protocol.ts";
import { FakeModel, toolNames } from "./helpers/fake-model.ts";
import { Runner, type RunnerOptions } from "./helpers/runner.ts";

const TOOLS = ["read_code_slice", "get_callers", "search_code"];
const SYSTEM_PROMPT = "YUANJIAN-SYSTEM-PROMPT-MARKER: read-only audit.";
const CRASH_HOOK = pathToFileURL(fileURLToPath(new URL("./helpers/crash.ts", import.meta.url))).href; // --import needs a file URL on Windows
const SHUTDOWN = { v: 1, type: "shutdown", req_id: "bye" };

/** Version of the SDK that is actually installed: the `ready` frame must report it, so bumping the dependency without the constant fails here. */
const installedSdkVersion: string = (() => {
  const manifest: unknown = JSON.parse(readFileSync(new URL("../node_modules/@earendil-works/pi-coding-agent/package.json", import.meta.url), "utf8"));
  return typeof manifest === "object" && manifest !== null && "version" in manifest && typeof manifest.version === "string" ? manifest.version : "";
})();

function init(runner: Runner, proxyUrl = "http://127.0.0.1:9/v1/tok_test"): InitFrame {
  return {
    v: 1,
    type: "init",
    req_id: "init",
    session_id: "sess_01",
    pi_session_file: runner.sessionFile,
    role: "hunter",
    model: "claude-sonnet-4",
    proxy_url: proxyUrl,
    allowed_tools: TOOLS,
    system_prompt: SYSTEM_PROMPT,
  };
}

function prompt(reqId: string, maxTurns = 15): PromptFrame {
  return { v: 1, type: "prompt", req_id: reqId, text: `prompt ${reqId}`, max_turns: maxTurns };
}

async function until(condition: () => boolean, timeoutMs = 2000): Promise<void> {
  const deadline = Date.now() + timeoutMs;
  while (!condition()) {
    assert.ok(Date.now() < deadline, "condition not met in time");
    await delay(10);
  }
}

/** Asserts the runner exits with `code` within `withinMs` from now (contract: 1s). */
async function expectExit(runner: Runner, code: number, withinMs = 1000): Promise<void> {
  assert.ok(await runner.waitExit(withinMs), `no exit within ${withinMs}ms\n${runner.debug()}`);
  assert.equal(runner.exited?.code, code, runner.debug());
}

/** Starts a ready runner, runs `body`, then always reaps the child and checks stdout stayed clean. */
async function withRunner(options: RunnerOptions, body: (runner: Runner, ready: ReadyFrame) => Promise<void>): Promise<void> {
  const runner = new Runner(options);
  // `outcome` keeps a failed body from being masked by the cleanup below.
  const outcome = await runner.next("ready").then((ready) => body(runner, ready)).then(() => null, (error: unknown) => error);
  await runner.dispose();
  assert.deepEqual(runner.noise, [], `stdout must carry protocol frames only\n${runner.debug()}`);
  if (outcome !== null) throw outcome;
}

test("ready frame, protocol errors before init, shutdown exits 0 within 1s", async () => {
  await withRunner({}, async (runner, ready) => {
    assert.notEqual(installedSdkVersion, "", "cannot read the installed SDK version");
    assert.deepEqual([ready.v, ready.sdk_version, typeof ready.pid], [1, installedSdkVersion, "number"]);
    await delay(150);
    assert.equal(runner.frames.length, 1, "stdout must stay silent until input arrives");

    await runner.send(prompt("early"));
    assert.equal((await runner.next("error")).code, "NOT_INITIALIZED");
    const hijack = init(runner);
    hijack.allowed_tools = ["bash"];
    await runner.send(hijack);
    assert.equal((await runner.next("error")).code, "TOOL_NOT_ALLOWED");

    await runner.send(SHUTDOWN);
    await expectExit(runner, 0);
  });
});

test("only proxy tools reach the model; tool roundtrip, usage, session file and resume", async () => {
  const model = new FakeModel([
    { text: "Inspecting.", toolCall: { name: "read_code_slice", args: { path: "src/parser.c" } } },
    { text: "FINAL: safe." },
    { text: "RESUMED: still safe." },
  ]);
  await model.start();
  const sessionDir = mkdtempSync(join(tmpdir(), "yj-resume-"));
  try {
    await withRunner({ sessionDir }, async (runner) => {
      await runner.send(init(runner, `${model.url}/v1/tok_test`));
      await runner.send(prompt("p1"));
      const call = await runner.next("tool_call");
      assert.deepEqual([call.req_id, call.tool, call.call_id, call.args], ["p1", "read_code_slice", "toolu_0", { path: "src/parser.c" }]);
      assert.equal(runner.frames.filter((frame) => frame.type === "text_delta").length, 1, "text before the tool call must stream");
      await runner.send({ v: 1, type: "tool_result", call_id: call.call_id, ok: true, content: "SLICE-CONTENT" });
      const end = await runner.next("turn_end");
      assert.deepEqual([end.req_id, end.stop_reason, end.usage], ["p1", "end_turn", { input_tokens: 6400, cached_tokens: 3600, output_tokens: 1280 }]);
      assert.ok(statSync(runner.sessionFile).size > 0, "session file must be persisted");
      await runner.send(SHUTDOWN);
      await expectExit(runner, 0);
    });
    await withRunner({ sessionDir }, async (runner) => {
      await runner.send(init(runner, `${model.url}/v1/tok_test`));
      await runner.send(prompt("p2"));
      assert.equal((await runner.next("turn_end")).stop_reason, "end_turn");
    });
  } finally {
    await model.close();
    rmSync(sessionDir, { recursive: true, force: true });
  }
  const [first, second, resumed] = model.requests;
  assert.deepEqual(model.requests.map((request) => toolNames(request.body)), [TOOLS, TOOLS, TOOLS], "the model may only see the proxy tools");
  assert.equal(first?.headers["x-api-key"], "yj-placeholder");
  assert.ok(JSON.stringify(first?.body).includes(SYSTEM_PROMPT), "init.system_prompt must reach the model");
  assert.ok(JSON.stringify(second?.body).includes("SLICE-CONTENT"), "tool_result must reach the model");
  const transcript = JSON.stringify(resumed?.body);
  assert.ok(
    transcript.includes("prompt p1") && transcript.includes("FINAL: safe.") && transcript.includes("prompt p2"),
    "a resumed session must carry the earlier turns",
  );
});

test("the wire comes from init.api (never the model name) and only the placeholder key is sent", async () => {
  const model = new FakeModel([{ text: "A" }, { text: "B" }]);
  await model.start();
  const options: RunnerOptions = { env: { ANTHROPIC_API_KEY: "sk-ant-REAL-LOOKING-KEY-0123456789" } };
  try {
    await withRunner(options, async (runner) => {
      const frame = init(runner, `${model.url}/v1/tok_test/`); // a trailing slash is tolerated
      frame.model = "gpt-4o";
      await runner.send(frame);
      await runner.send(prompt("p1"));
      await runner.next("turn_end");
    });
    await withRunner(options, async (runner) => {
      // A GLM-style gateway base path must survive: pi-runner never appends anything itself.
      const frame = init(runner, `${model.url}/v1/tok_test/api/paas/v4`);
      frame.api = "openai-completions";
      frame.allowed_tools = [];
      await runner.send(frame);
      await runner.send(prompt("p2"));
      await runner.next("turn_end");
    });
  } finally {
    await model.close();
  }
  assert.deepEqual(model.requests.map((request) => request.path), ["/v1/tok_test/v1/messages", "/v1/tok_test/api/paas/v4/chat/completions"]);
  assert.deepEqual(
    model.requests.map((request) => request.headers["x-api-key"] ?? request.headers["authorization"]),
    ["yj-placeholder", "Bearer yj-placeholder"],
  );
  assert.deepEqual(toolNames(model.requests[1]?.body), [], "allowed_tools: [] must advertise no tool");
});

test("stdin EOF drains the trailing frame and exits 0 within 1s: idle, after init, mid-turn", async () => {
  await withRunner({}, async (runner) => {
    runner.end();
    await expectExit(runner, 0);
  });
  await withRunner({}, async (runner) => {
    // No trailing newline: the frame must still be handled before the process exits.
    runner.sendRaw(JSON.stringify(init(runner, "ftp://not-a-proxy")));
    runner.end();
    assert.equal((await runner.next("error")).code, "INIT_FAILED");
    await expectExit(runner, 0);
  });
  const model = new FakeModel([{ text: "PARTIAL", hang: true }]);
  await model.start();
  try {
    await withRunner({}, async (runner) => {
      await runner.send(init(runner, `${model.url}/v1/tok_test`));
      await runner.send(prompt("p1"));
      assert.equal((await runner.next("text_delta")).delta, "PARTIAL");
      runner.end();
      await expectExit(runner, 0);
    });
  } finally {
    await model.close();
  }
});

test("malformed, invalid, 4 MiB and >4 MiB lines: structured errors, runner stays alive", async () => {
  await withRunner({}, async (runner) => {
    const nextError = () => runner.next("error");
    runner.sendRaw("{not json\n" + JSON.stringify({ ...prompt("r9"), max_turns: 0 }) + "\n");
    const [malformed, invalid] = [await nextError(), await nextError()];
    assert.deepEqual([malformed.code, malformed.req_id, invalid.code, invalid.req_id], ["INVALID_JSON", null, "INVALID_FRAME", "r9"]);

    // Exactly 4 MiB is still a frame (rejected only because no init succeeded); one byte more is not.
    const empty = JSON.stringify({ ...prompt("r_big"), text: "" });
    runner.sendRaw(`${JSON.stringify({ ...prompt("r_big"), text: "y".repeat(MAX_FRAME_BYTES - empty.length) })}\n`);
    assert.equal((await nextError()).req_id, "r_big");
    // Reported the moment the cap is crossed; the newline still ends the line, so the next frame is not swallowed.
    runner.sendRaw("x".repeat(MAX_FRAME_BYTES + 1));
    const oversized = await nextError();
    assert.deepEqual([oversized.code, oversized.req_id], ["FRAME_TOO_LARGE", null]);
    runner.sendRaw("\n");

    // Frames Go may never send, but the parser must answer each one precisely and keep req_id for the reply.
    const cases: readonly [object, string][] = [
      [{ v: 1, type: "teleport", req_id: "r_unk" }, "INVALID_FRAME"],
      [{ v: 1, type: "tool_result", call_id: "c", ok: true, content: "", truncated: "yes" }, "INVALID_FRAME"],
      [{ v: 1, type: "prompt", req_id: "r_crlf", text: "hi", max_turns: 1 }, "NOT_INITIALIZED"],
    ];
    for (const [frame, code] of cases) {
      runner.sendRaw(`${JSON.stringify(frame)}\r\n`); // CRLF endings from a Windows parent are fine
      const reply = await nextError();
      assert.deepEqual([reply.code, reply.req_id], [code, "req_id" in frame ? frame.req_id : null]);
    }

    assert.equal(runner.exited, null, "bad input must not kill the runner");
    await runner.send(SHUTDOWN);
    await expectExit(runner, 0);
  });
});

test("cancel aborts the in-flight model request, reports cancelled, and the runner keeps serving", async () => {
  const model = new FakeModel([{ text: "PARTIAL", hang: true }]);
  await model.start();
  try {
    await withRunner({}, async (runner) => {
      await runner.send(init(runner, `${model.url}/v1/tok_test`));
      await runner.send(prompt("p1"));
      assert.equal((await runner.next("text_delta")).delta, "PARTIAL");
      await runner.send(prompt("p2"));
      assert.equal((await runner.next("error")).code, "ALREADY_RUNNING");
      await runner.send({ v: 1, type: "cancel", req_id: "c1" });
      const end = await runner.next("turn_end");
      assert.deepEqual([end.req_id, end.stop_reason], ["p1", "cancelled"]);
      // Observed while the runner is still alive, so the abort came from `cancel`, not from exit.
      await until(() => model.aborted === 1);
      assert.equal(runner.exited, null);
      await runner.send(prompt("p3"));
      assert.equal((await runner.next("turn_end")).stop_reason, "end_turn");
      await runner.send(SHUTDOWN);
      await expectExit(runner, 0);
    });
  } finally {
    await model.close();
  }
});

test("max_turns stops the run with stop_reason max_turns and no extra model request", async () => {
  const model = new FakeModel([{ text: "step", toolCall: { name: "read_code_slice", args: { path: "a" } } }, { text: "NEVER REQUESTED" }]);
  await model.start();
  try {
    await withRunner({}, async (runner) => {
      await runner.send(init(runner, `${model.url}/v1/tok_test`));
      await runner.send(prompt("p1", 1));
      const end = await runner.next("turn_end");
      assert.deepEqual([end.req_id, end.stop_reason], ["p1", "max_turns"]);
      assert.equal(model.requests.length, 1, "the run must not reach the model a second time");
      assert.equal(runner.frames.some((frame) => frame.type === "tool_call"), false, "a tool call past the limit must not reach Go");
      await runner.send(SHUTDOWN);
      await expectExit(runner, 0);
    });
  } finally {
    await model.close();
  }
});

test("only an HTTP 429 is reported as MODEL_HTTP_429, by status, and it is never re-sent automatically", async () => {
  const model = new FakeModel([{ status: 429 }, { status: 503, error: "rate limited, back off" }, { status: 429, error: "quota exhausted for this key" }, { status: 429 }]);
  await model.start();
  try {
    await withRunner({}, async (runner) => {
      await runner.send(init(runner, `${model.url}/v1/tok_test`));
      await runner.send(prompt("p1"));
      assert.deepEqual([(await runner.next("error")).code, model.requests.length], ["MODEL_HTTP_429", 1]);
      await delay(2600); // the SDK's default retry delay is 2s: a re-send would have landed by now
      assert.equal(model.requests.length, 1, "a 429 must not be retried");
      assert.equal(runner.frames.filter((frame) => frame.type === "turn_end").length, 0, "an error ends the turn");

      // A 503 whose body talks about rate limits is an upstream outage, not the proxy's circuit breaker.
      await runner.send(prompt("p2"));
      assert.equal((await runner.next("error")).code, "MODEL_ERROR");
      // A 429 is recognised by its status even when the body says nothing about rate limits.
      await runner.send(prompt("p3"));
      assert.equal((await runner.next("error")).code, "MODEL_HTTP_429");
      await runner.send(SHUTDOWN);
      await expectExit(runner, 0);
    });
    // The OpenAI-compatible wire spells the status differently ("429: ..."): it must be recognised just the same.
    await withRunner({}, async (runner) => {
      const frame = init(runner, `${model.url}/v1/tok_test`);
      frame.model = "gpt-4o";
      frame.api = "openai-completions";
      await runner.send(frame);
      await runner.send(prompt("p4"));
      assert.equal((await runner.next("error")).code, "MODEL_HTTP_429");
    });
  } finally {
    await model.close();
  }
});

test("cancel while a tool call is waiting on Go ends the turn as cancelled without another model request", async () => {
  const model = new FakeModel([{ text: "Reading.", toolCall: { name: "read_code_slice", args: { path: "a" } } }, { text: "FINAL" }]);
  await model.start();
  try {
    await withRunner({}, async (runner) => {
      await runner.send(init(runner, `${model.url}/v1/tok_test`));
      await runner.send(prompt("p1"));
      assert.equal((await runner.next("tool_call")).call_id, "toolu_0");
      await runner.send({ v: 1, type: "cancel", req_id: "c1" });
      const end = await runner.next("turn_end");
      assert.deepEqual([end.req_id, end.stop_reason], ["p1", "cancelled"]);
      assert.equal(model.requests.length, 1, "the suspended tool call must be settled locally, not answered by the model");
      // Go's answer arrives after the turn is gone: it is dropped, and the runner still serves the next turn.
      await runner.send({ v: 1, type: "tool_result", call_id: "toolu_0", ok: true, content: "TOO LATE" });
      await runner.send(prompt("p2"));
      assert.equal((await runner.next("turn_end")).stop_reason, "end_turn");
      await runner.send(SHUTDOWN);
      await expectExit(runner, 0);
    });
  } finally {
    await model.close();
  }
});

test("an uncaught exception fails fast with a non-zero exit instead of limping on", async () => {
  await withRunner({ nodeArgs: ["--import", CRASH_HOOK] }, async (runner) => {
    await expectExit(runner, 1);
    assert.match(runner.stderr, /yj-test-crash/);
  });
});

test("find_reusable_symbols exposes strict parameter schema to the model", async () => {
  const model = new FakeModel([{ text: "Done." }]);
  await model.start();
  try {
    await withRunner({}, async (runner) => {
      const frame = init(runner, `${model.url}/v1/tok_test`);
      frame.allowed_tools = ["find_reusable_symbols"];
      await runner.send(frame);
      await runner.send(prompt("p1"));
      await runner.next("turn_end");
      await runner.send(SHUTDOWN);
      await expectExit(runner, 0);
    });
  } finally {
    await model.close();
  }
  const body: unknown = model.requests[0]?.body;
  assert.ok(typeof body === "object" && body !== null && "tools" in body && Array.isArray(body.tools));
  const tool: unknown = body.tools.find((item: unknown) => typeof item === "object" && item !== null && "name" in item && item.name === "find_reusable_symbols");
  assert.ok(typeof tool === "object" && tool !== null && "input_schema" in tool);
  const schema: unknown = tool.input_schema;
  assert.ok(typeof schema === "object" && schema !== null && "properties" in schema && "required" in schema && "additionalProperties" in schema);
  assert.deepEqual(schema.required, ["intent"]);
  assert.equal(schema.additionalProperties, false);
  const props: unknown = schema.properties;
  assert.ok(typeof props === "object" && props !== null && "intent" in props && "target_dir" in props && "limit" in props);
});
