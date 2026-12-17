/**
 * pi-runner: thin v=1 JSONL bridge between the Yuanjian Go host and the
 * official Pi coding agent SDK. stdout carries protocol frames only; stderr
 * carries diagnostics. Built-in Pi tools and project-local extensions are
 * disabled; the only tools exposed to the model are Go-provided proxies.
 */
import fs from "node:fs";
import path from "node:path";
import process from "node:process";
import type {
  AgentSession,
  AgentSessionEvent,
  ResourceLoader,
} from "@earendil-works/pi-coding-agent";
import {
  BUILTIN_TOOL_NAMES,
  MAX_FRAME_BYTES,
  SDK_VERSION,
  parseClientFrame,
  type ClientFrame,
  type ErrorCode,
  type InitFrame,
  type PromptFrame,
  type ServerFrame,
  type TurnStopReason,
  type Usage,
} from "./protocol.js";

const PROVIDER_ID = "yuanjian-proxy";
const PLACEHOLDER_API_KEY = "yj-placeholder";
const MODEL_CONTEXT_WINDOW = 128_000;
const MODEL_MAX_TOKENS = 16_384;
const BUILTIN_TOOL_SET = new Set(BUILTIN_TOOL_NAMES);

interface ActiveTurn {
  reqId: string;
  maxTurns: number;
  assistantTurns: number;
  usage: Usage;
  lastStopReason: string | null;
  lastErrorMessage: string | null;
  cancelRequested: boolean;
  maxTurnsReached: boolean;
}

interface SessionState {
  session: AgentSession;
  unsubscribe: () => void;
}

let sessionState: SessionState | null = null;
let activeTurn: ActiveTurn | null = null;
let commandChain: Promise<void> = Promise.resolve();
let shuttingDown = false;

// ---------------------------------------------------------------------------
// Output protection
// ---------------------------------------------------------------------------

function logStderr(message: string): void {
  process.stderr.write(`${message}\n`);
}

function errorMessage(error: unknown): string {
  if (error instanceof Error) return error.message;
  return String(error);
}

/** Keeps stdout reserved for protocol frames even if the SDK logs. */
function redirectConsoleToStderr(): void {
  const toStderr = (...args: unknown[]): void => {
    console.error(...args);
  };
  console.log = toStderr;
  console.info = toStderr;
  console.debug = toStderr;
  console.warn = toStderr;
}

function writeFrame(frame: ServerFrame): void {
  process.stdout.write(`${JSON.stringify(frame)}\n`);
}

function sendError(reqId: string | null, code: ErrorCode, message: string): void {
  writeFrame({ v: 1, type: "error", req_id: reqId, code, message });
}

// ---------------------------------------------------------------------------
// SDK setup
// ---------------------------------------------------------------------------

redirectConsoleToStderr();

const sdk = await import("@earendil-works/pi-coding-agent");
const { ProxyToolBridge } = await import("./bridge-tools.js");

const bridge = new ProxyToolBridge({
  emit: writeFrame,
  getReqId: () => activeTurn?.reqId ?? "",
});

function resolveWire(model: string, proxyUrl: string): {
  api: "anthropic-messages" | "openai-completions";
  baseUrl: string;
} {
  let parsed: URL;
  try {
    parsed = new URL(proxyUrl);
  } catch {
    throw new Error(`invalid proxy_url: ${proxyUrl}`);
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    throw new Error(`proxy_url must use http(s): ${proxyUrl}`);
  }
  const base = proxyUrl.replace(/\/+$/, "");
  const normalized = model.trim().toLowerCase();
  const openaiWire =
    normalized.startsWith("openai/") ||
    /^(gpt-|o[134](?:-|$)|chatgpt|deepseek|qwen|glm|llama|mistral|grok)/.test(normalized);
  if (openaiWire) {
    return { api: "openai-completions", baseUrl: `${base}/v1` };
  }
  return { api: "anthropic-messages", baseUrl: base };
}

function createResourceLoader(systemPrompt: string): ResourceLoader {
  const extensions = { extensions: [], errors: [], runtime: sdk.createExtensionRuntime() };
  return {
    getExtensions: () => extensions,
    getSkills: () => ({ skills: [], diagnostics: [] }),
    getPrompts: () => ({ prompts: [], diagnostics: [] }),
    getThemes: () => ({ themes: [], diagnostics: [] }),
    getAgentsFiles: () => ({ agentsFiles: [] }),
    getSystemPrompt: () => systemPrompt,
    getSystemPromptSource: () => undefined,
    getAppendSystemPrompt: () => [],
    getAppendSystemPromptSources: () => [],
    extendResources: () => {},
    reload: async () => {},
  };
}

function assertToolIsolation(session: AgentSession, allowedTools: readonly string[]): void {
  const expected = new Set(allowedTools);
  const active = session.getActiveToolNames();
  if (active.length !== expected.size || active.some((name) => !expected.has(name))) {
    throw new Error(
      `active tool isolation mismatch: expected [${allowedTools.join(", ")}], got [${active.join(", ")}]`,
    );
  }
  const builtinLeak = active.find((name) => BUILTIN_TOOL_SET.has(name));
  if (builtinLeak !== undefined) {
    throw new Error(`built-in tool leaked into session: ${builtinLeak}`);
  }
  const unexpectedRegistered = session
    .getAllTools()
    .map((tool) => tool.name)
    .find((name) => !expected.has(name));
  if (unexpectedRegistered !== undefined) {
    throw new Error(`unexpected registered tool: ${unexpectedRegistered}`);
  }
}

async function createSessionState(frame: InitFrame): Promise<SessionState> {
  const sessionFile = path.resolve(frame.pi_session_file);
  const configuredDir = process.env["YUANJIAN_SESSION_DIR"]?.trim();
  const sessionDir = path.resolve(configuredDir && configuredDir.length > 0 ? configuredDir : path.dirname(sessionFile));
  fs.mkdirSync(sessionDir, { recursive: true });
  fs.mkdirSync(path.dirname(sessionFile), { recursive: true });
  const agentDir = path.join(sessionDir, "pi-agent");
  fs.mkdirSync(agentDir, { recursive: true });

  const runtime = await sdk.ModelRuntime.create({
    modelsPath: null,
    authPath: path.join(agentDir, "auth.json"),
    allowModelNetwork: false,
    refreshOnCreate: false,
  });
  const { api, baseUrl } = resolveWire(frame.model, frame.proxy_url);
  runtime.registerProvider(PROVIDER_ID, {
    name: "Yuanjian Proxy",
    baseUrl,
    api,
    apiKey: PLACEHOLDER_API_KEY,
    models: [
      {
        id: frame.model,
        name: frame.model,
        reasoning: false,
        input: ["text"],
        cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
        contextWindow: MODEL_CONTEXT_WINDOW,
        maxTokens: MODEL_MAX_TOKENS,
      },
    ],
  });
  const model = runtime.getModel(PROVIDER_ID, frame.model);
  if (model === undefined) {
    await runtime.settleCredentialWrites().catch(() => {});
    throw new Error(`failed to register model "${frame.model}"`);
  }

  const settingsManager = sdk.SettingsManager.inMemory({
    retry: { enabled: false, maxRetries: 0, provider: { maxRetries: 0 } },
    compaction: { enabled: false },
  });
  const sessionManager = sdk.SessionManager.open(sessionFile, sessionDir, sessionDir);

  let session: AgentSession;
  try {
    const created = await sdk.createAgentSession({
      cwd: sessionDir,
      agentDir,
      modelRuntime: runtime,
      model,
      noTools: "all",
      tools: [...frame.allowed_tools],
      customTools: bridge.createTools(frame.allowed_tools),
      resourceLoader: createResourceLoader(frame.system_prompt),
      sessionManager,
      settingsManager,
    });
    session = created.session;
    try {
      assertToolIsolation(session, frame.allowed_tools);
    } catch (error) {
      session.dispose();
      throw error;
    }
  } catch (error) {
    await runtime.settleCredentialWrites().catch(() => {});
    throw error;
  }

  const unsubscribe = session.subscribe(onSessionEvent);
  return { session, unsubscribe };
}

// ---------------------------------------------------------------------------
// Session / turn lifecycle
// ---------------------------------------------------------------------------

function accumulateUsage(total: Usage, usage: { input: number; output: number; cacheRead: number }): void {
  const tokens = (value: number): number => (Number.isFinite(value) && value > 0 ? Math.trunc(value) : 0);
  total.input_tokens += tokens(usage.input);
  total.cached_tokens += tokens(usage.cacheRead);
  total.output_tokens += tokens(usage.output);
}

function modelErrorCode(message: string): ErrorCode {
  if (/(^|\D)429(\D|$)|rate[_ -]?limit|too many requests/i.test(message)) return "MODEL_HTTP_429";
  return "MODEL_ERROR";
}

function onSessionEvent(event: AgentSessionEvent): void {
  const turn = activeTurn;
  if (turn === null) return;

  if (event.type === "message_update") {
    const update = event.assistantMessageEvent;
    if (update.type === "text_delta" && update.delta.length > 0) {
      writeFrame({ v: 1, type: "text_delta", req_id: turn.reqId, delta: update.delta });
    }
    return;
  }

  if (event.type === "message_end" && event.message.role === "assistant") {
    accumulateUsage(turn.usage, event.message.usage);
    turn.lastStopReason = event.message.stopReason;
    turn.lastErrorMessage = event.message.errorMessage ?? null;
    return;
  }

  if (
    event.type === "turn_end" &&
    event.message.role === "assistant"
  ) {
    turn.assistantTurns += 1;
    if (
      turn.maxTurns > 0 &&
      turn.assistantTurns >= turn.maxTurns &&
      event.message.stopReason === "toolUse" &&
      !turn.cancelRequested
    ) {
      turn.maxTurnsReached = true;
      void sessionState?.session.abort().catch((error: unknown) => {
        logStderr(`abort after max_turns failed: ${errorMessage(error)}`);
      });
    }
  }
}

function mapStopReason(turn: ActiveTurn): TurnStopReason {
  switch (turn.lastStopReason) {
    case "stop":
      return "end_turn";
    case "length":
      return "max_tokens";
    case "toolUse":
      return turn.maxTurnsReached ? "max_turns" : "end_turn";
    case "error":
      return "error";
    case "aborted":
      return "cancelled";
    default:
      return "end_turn";
  }
}

function emitTurnEnd(turn: ActiveTurn, stopReason: TurnStopReason): void {
  writeFrame({
    v: 1,
    type: "turn_end",
    req_id: turn.reqId,
    stop_reason: stopReason,
    usage: turn.usage,
  });
}

async function runTurn(state: SessionState, frame: PromptFrame, turn: ActiveTurn): Promise<void> {
  let thrown: unknown = null;
  try {
    await state.session.prompt(frame.text, { expandPromptTemplates: false });
  } catch (error) {
    thrown = error;
  }

  try {
    if (activeTurn !== turn) return;
    if (turn.cancelRequested) {
      emitTurnEnd(turn, "cancelled");
      return;
    }
    if (turn.maxTurnsReached) {
      emitTurnEnd(turn, "max_turns");
      return;
    }
    if (thrown !== null) {
      const message = errorMessage(thrown);
      sendError(turn.reqId, modelErrorCode(message), message);
      return;
    }
    const stopReason = mapStopReason(turn);
    if (stopReason === "error") {
      const message = turn.lastErrorMessage ?? "model request failed";
      sendError(turn.reqId, modelErrorCode(message), message);
      return;
    }
    emitTurnEnd(turn, stopReason);
  } finally {
    if (activeTurn === turn) activeTurn = null;
  }
}

function handlePrompt(frame: PromptFrame): void {
  if (sessionState === null) {
    sendError(frame.req_id, "NOT_INITIALIZED", "init frame must succeed before prompt");
    return;
  }
  if (activeTurn !== null) {
    sendError(frame.req_id, "ALREADY_RUNNING", `turn "${activeTurn.reqId}" is still running`);
    return;
  }
  const state = sessionState;
  const turn: ActiveTurn = {
    reqId: frame.req_id,
    maxTurns: frame.max_turns,
    assistantTurns: 0,
    usage: { input_tokens: 0, cached_tokens: 0, output_tokens: 0 },
    lastStopReason: null,
    lastErrorMessage: null,
    cancelRequested: false,
    maxTurnsReached: false,
  };
  activeTurn = turn;
  void runTurn(state, frame, turn).catch((error: unknown) => {
    logStderr(`turn "${turn.reqId}" failed unexpectedly: ${errorMessage(error)}`);
    if (activeTurn === turn) activeTurn = null;
    sendError(turn.reqId, "INTERNAL_ERROR", errorMessage(error));
  });
}

function cancelActiveTurn(): void {
  const turn = activeTurn;
  if (turn === null || sessionState === null) return;
  turn.cancelRequested = true;
  void sessionState.session.abort().catch((error: unknown) => {
    logStderr(`abort failed: ${errorMessage(error)}`);
  });
  bridge.cancelPending("Tool call cancelled");
}

async function handleInit(frame: InitFrame): Promise<void> {
  if (activeTurn !== null) {
    sendError(frame.req_id, "ALREADY_RUNNING", `turn "${activeTurn.reqId}" is still running`);
    return;
  }
  const forbidden = frame.allowed_tools.find((name) => BUILTIN_TOOL_SET.has(name));
  if (forbidden !== undefined) {
    sendError(frame.req_id, "TOOL_NOT_ALLOWED", `built-in tool "${forbidden}" cannot be exposed`);
    return;
  }
  if (sessionState !== null) {
    sessionState.unsubscribe();
    sessionState.session.dispose();
    sessionState = null;
  }
  bridge.cancelPending("Session re-initialized");
  try {
    sessionState = await createSessionState(frame);
  } catch (error) {
    sendError(frame.req_id, "INIT_FAILED", errorMessage(error));
  }
}

// ---------------------------------------------------------------------------
// Frame dispatch and stdin framing
// ---------------------------------------------------------------------------

type QueuedFrame = Extract<ClientFrame, { type: "init" | "prompt" | "cancel" }>;

async function handleCommand(frame: QueuedFrame): Promise<void> {
  if (frame.type === "init") {
    await handleInit(frame);
  } else if (frame.type === "prompt") {
    handlePrompt(frame);
  } else {
    cancelActiveTurn();
  }
}

function enqueueCommand(frame: QueuedFrame): void {
  commandChain = commandChain
    .then(() => handleCommand(frame))
    .catch((error: unknown) => {
      const message = errorMessage(error);
      logStderr(`command failed: ${message}`);
      sendError(null, "INTERNAL_ERROR", message);
    });
}

function handleLine(line: string): void {
  if (line.trim().length === 0) return;
  const result = parseClientFrame(line);
  if (!result.ok) {
    sendError(result.req_id, result.code, result.message);
    return;
  }
  const frame = result.frame;
  if (frame.type === "tool_result") {
    if (!bridge.resolveToolResult(frame)) {
      logStderr(`ignoring tool_result for unknown call_id "${frame.call_id}"`);
    }
  } else if (frame.type === "shutdown") {
    gracefulExit();
  } else {
    enqueueCommand(frame);
  }
}

/** Reads UTF-8 JSONL lines from stdin with a hard per-line byte cap. */
function startLineReader(onLine: (line: string) => void, onOversize: () => void): void {
  let chunks: Buffer[] = [];
  let buffered = 0;
  let discarding = false;

  const reset = (): void => {
    chunks = [];
    buffered = 0;
    discarding = false;
  };

  const append = (slice: Buffer): void => {
    if (discarding || slice.length === 0) return;
    if (buffered + slice.length > MAX_FRAME_BYTES + 1) {
      discarding = true;
      chunks = [];
      buffered = 0;
      return;
    }
    chunks.push(slice);
    buffered += slice.length;
  };

  const finishLine = (): void => {
    if (discarding) {
      reset();
      onOversize();
      return;
    }
    const raw = chunks.length === 1 ? chunks[0]! : Buffer.concat(chunks, buffered);
    reset();
    const line =
      raw.length > 0 && raw[raw.length - 1] === 0x0d ? raw.subarray(0, raw.length - 1) : raw;
    if (line.length > MAX_FRAME_BYTES) {
      onOversize();
      return;
    }
    onLine(line.toString("utf8"));
  };

  process.stdin.on("data", (chunk: Buffer | string) => {
    const buf = typeof chunk === "string" ? Buffer.from(chunk) : chunk;
    let offset = 0;
    while (offset < buf.length) {
      const newline = buf.indexOf(0x0a, offset);
      if (newline === -1) {
        append(buf.subarray(offset));
        break;
      }
      append(buf.subarray(offset, newline));
      finishLine();
      offset = newline + 1;
    }
  });

  process.stdin.on("end", () => {
    if (discarding) {
      reset();
      onOversize();
      return;
    }
    if (buffered > 0) finishLine();
  });
}

function gracefulExit(): void {
  if (!shuttingDown) {
    shuttingDown = true;
    try {
      bridge.cancelPending("Runner shutting down");
      sessionState?.unsubscribe();
      sessionState?.session.dispose();
    } catch (error) {
      logStderr(`graceful shutdown failed: ${errorMessage(error)}`);
    }
    sessionState = null;
  }
  if (process.stdout.writableLength === 0) {
    process.exit(0);
  }
  const force = setTimeout(() => process.exit(0), 200);
  process.stdout.write("", () => {
    clearTimeout(force);
    process.exit(0);
  });
}

// ---------------------------------------------------------------------------
// Startup
// ---------------------------------------------------------------------------

process.on("uncaughtException", (error) => {
  logStderr(`uncaught exception: ${errorMessage(error)}`);
});
process.on("unhandledRejection", (reason) => {
  logStderr(`unhandled rejection: ${errorMessage(reason)}`);
});

process.stdout.on("error", () => gracefulExit());
process.stdin.on("error", (error) => {
  logStderr(`stdin error: ${errorMessage(error)}`);
  gracefulExit();
});

writeFrame({ v: 1, type: "ready", sdk_version: SDK_VERSION, pid: process.pid });
startLineReader(handleLine, () => {
  sendError(null, "FRAME_TOO_LARGE", `stdin line exceeds ${MAX_FRAME_BYTES} bytes`);
});
process.stdin.on("end", () => gracefulExit());
process.stdin.on("close", () => gracefulExit());
