/**
 * pi-runner: thin v=1 JSONL bridge between the Yuanjian Go host and the Pi
 * coding agent SDK. stdout carries protocol frames only (stderr carries
 * diagnostics). Built-in tools and project-local extensions are disabled, so
 * the only tools the model can reach are the Go-provided proxies.
 */
import fs from "node:fs";
import path from "node:path";
import process from "node:process";
import { setTimeout as delay } from "node:timers/promises";
import type { AgentSession, AgentSessionEvent, ResourceLoader } from "@earendil-works/pi-coding-agent";
import { ProxyToolBridge } from "./bridge-tools.js";
import {
  BUILTIN_TOOL_NAMES, DEFAULT_MODEL_API, MAX_FRAME_BYTES, SDK_VERSION, parseClientFrame,
  type ErrorCode, type InitFrame, type PromptFrame, type ServerFrame, type TurnStopReason, type Usage,
} from "./protocol.js";

const PROVIDER_ID = "yuanjian-proxy";
/** Never a real key: the Go ModelProxy swaps this placeholder for the DPAPI-held secret. */
const PLACEHOLDER_API_KEY = "yj-placeholder";
const BUILTIN_TOOLS = new Set(BUILTIN_TOOL_NAMES);
/** Upper bound for draining work and flushing stdout, keeping shutdown under the 1s contract. */
const EXIT_GRACE_MS = 300;

interface RunnerSession {
  session: AgentSession;
  dispose: () => void;
}

/** One `prompt` run: accumulates what the SDK reports until `session.prompt()` settles. */
interface Turn {
  reqId: string;
  maxTurns: number;
  turns: number;
  usage: Usage;
  lastStop: string | null;
  lastError: string | null;
  cancelled: boolean;
  maxTurnsHit: boolean;
}

let sessionState: RunnerSession | null = null;
let turn: Turn | null = null;
/** Serialises init/prompt/cancel so a prompt can never overtake a pending init. */
let commands: Promise<void> = Promise.resolve();
/** null while running; set once an exit is requested. A non-zero code always wins over 0. */
let exitCode: number | null = null;

/** Captured before the takeover below: the only path allowed to write frames. */
const writeRaw = process.stdout.write.bind(process.stdout);

function send(frame: ServerFrame): void {
  writeRaw(`${JSON.stringify(frame)}\n`);
}

function sendError(reqId: string | null, code: ErrorCode, message: string): void {
  send({ v: 1, type: "error", req_id: reqId, code, message });
}

function log(message: string): void {
  process.stderr.write(`${message}\n`);
}

// Reroute every other write (console.* or a direct process.stdout.write from the
// SDK) to stderr instead of letting it corrupt the JSONL stream.
process.stdout.write = new Proxy(process.stdout.write, {
  apply: (_target, _this, args: unknown[]) => Reflect.apply(process.stderr.write, process.stderr, args),
});

/** Exits once every frame written so far has left stdout; the timer guards a blocked or broken pipe. */
function exit(): void {
  writeRaw("", () => process.exit(exitCode ?? 1));
  setTimeout(() => process.exit(exitCode ?? 1), EXIT_GRACE_MS);
}

/** After an uncaught error the process state is untrusted: log and exit non-zero so Go can recover. */
function failFast(reason: unknown): void {
  log(`fatal: ${reason instanceof Error ? (reason.stack ?? reason.message) : String(reason)}`);
  exitCode ||= 1;
  exit();
}

/** Handles `shutdown` and stdin EOF alike: drain queued commands, release the session, exit 0. */
async function shutdown(): Promise<void> {
  if (exitCode !== null) return;
  exitCode = 0;
  await Promise.race([commands, delay(EXIT_GRACE_MS)]);
  bridge.cancelPending();
  turn = null;
  sessionState?.dispose(); // also aborts an in-flight model request
  exit();
}

function describe(error: unknown): string {
  return error instanceof Error ? error.message : String(error);
}

/**
 * HTTP status of a failed model request. pi-ai's thrown errors carry a structured `status`, but the agent
 * loop keeps only `error.message`, so fall back to the three spellings pi-ai documents for it:
 * "<status> <body>" (Anthropic SDK), "<status>: <body>" (OpenAI SDK), "<label> returned <status>" (pi-ai's own fetch).
 * Never key on words such as "rate limit": a 503 can say that too.
 */
const statusInMessage: readonly RegExp[] = [/^(\d{3})\b/, /\breturned (\d{3})\b/];

function httpStatus(error: unknown): number | undefined {
  const status: unknown = typeof error === "object" && error !== null ? Reflect.get(error, "status") : undefined;
  if (typeof status === "number") return status;
  const message = describe(error);
  for (const pattern of statusInMessage) {
    const code = pattern.exec(message)?.[1];
    if (code !== undefined) return Number(code);
  }
  return undefined;
}

// Registered before the SDK loads so nothing can fail silently during startup.
process.on("uncaughtException", failFast);
process.on("unhandledRejection", failFast);

const sdk = await import("@earendil-works/pi-coding-agent");
const bridge = new ProxyToolBridge(send, () => turn?.reqId ?? "");

/** Explicit loader: no discovery of `.pi/` extensions, skills, prompts or project files. */
function controlledResources(systemPrompt: string): ResourceLoader {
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

async function openSession(init: InitFrame): Promise<RunnerSession> {
  const sessionFile = path.resolve(init.pi_session_file);
  const sessionDir = path.resolve(process.env["YUANJIAN_SESSION_DIR"]?.trim() || path.dirname(sessionFile));
  const agentDir = path.join(sessionDir, "pi-agent");
  for (const dir of [sessionDir, path.dirname(sessionFile), agentDir]) fs.mkdirSync(dir, { recursive: true });

  const proxy = new URL(init.proxy_url); // throws on malformed input
  if (proxy.protocol !== "http:" && proxy.protocol !== "https:") throw new Error(`proxy_url must be http(s), got "${proxy.protocol}"`);
  const api = init.api ?? DEFAULT_MODEL_API;
  const runtime = await sdk.ModelRuntime.create({
    modelsPath: null,
    authPath: path.join(agentDir, "auth.json"),
    allowModelNetwork: false,
    refreshOnCreate: false,
  });
  runtime.registerProvider(PROVIDER_ID, {
    name: PROVIDER_ID,
    // Used verbatim: Pi appends /v1/messages (Anthropic) or /chat/completions (OpenAI), so
    // Go puts the provider's own base path (e.g. /v1, /api/paas/v4) after the proxy token.
    baseUrl: init.proxy_url.replace(/\/+$/, ""),
    api,
    apiKey: PLACEHOLDER_API_KEY,
    models: [{
      id: init.model, name: init.model, reasoning: false, input: ["text"],
      cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 }, contextWindow: 128_000, maxTokens: 32_768,
    }],
  });
  const model = runtime.getModel(PROVIDER_ID, init.model);
  // Without this guard the SDK would silently fall back to its first available model.
  if (model === undefined) throw new Error(`model "${init.model}" was not registered`);

  // In-memory settings only. Retry stays off so a 429 from the proxy's circuit breaker is
  // reported at once instead of being re-sent; cache warming stays off because warm requests
  // are paid model calls nobody asked for. Compaction keeps Pi's native default.
  const settingsManager = sdk.SettingsManager.inMemory({
    retry: { enabled: false, maxRetries: 0, provider: { maxRetries: 0 } },
    cacheWarming: "off",
  });
  const { session } = await sdk.createAgentSession({
    cwd: sessionDir, agentDir, modelRuntime: runtime, model,
    noTools: "all",
    tools: [...init.allowed_tools],
    customTools: bridge.createTools(init.allowed_tools),
    resourceLoader: controlledResources(init.system_prompt),
    sessionManager: sdk.SessionManager.open(sessionFile, sessionDir, sessionDir),
    settingsManager,
  });
  // Fail closed if the SDK activated anything beyond the requested proxy tools.
  const active = session.getActiveToolNames();
  const foreign = session.getAllTools().filter((tool) => !init.allowed_tools.includes(tool.name)).map((tool) => tool.name);
  if (foreign.length > 0 || active.length !== init.allowed_tools.length) {
    session.dispose();
    throw new Error(`tool isolation violated: active [${active.join(", ")}], unexpected [${foreign.join(", ")}]`);
  }
  const unsubscribe = session.subscribe(onSessionEvent);
  return { session, dispose: () => { unsubscribe(); session.dispose(); } };
}

function abortTurn(): void {
  if (turn === null || sessionState === null) return;
  void sessionState.session.abort().catch((error: unknown) => {
    log(`abort failed: ${String(error)}`);
  });
}

function onSessionEvent(event: AgentSessionEvent): void {
  if (turn === null || turn.maxTurnsHit) return;
  if (event.type === "message_update") {
    if (event.assistantMessageEvent.type === "text_delta") {
      send({ v: 1, type: "text_delta", req_id: turn.reqId, delta: event.assistantMessageEvent.delta });
    } else if (event.assistantMessageEvent.type === "thinking_delta") {
      send({ v: 1, type: "thinking_delta", req_id: turn.reqId, delta: event.assistantMessageEvent.delta });
    }
    return;
  }
  if (event.type !== "message_end" || event.message.role !== "assistant") return;
  const { stopReason, errorMessage, usage } = event.message;
  turn.turns += 1;
  turn.lastStop = stopReason;
  turn.lastError = errorMessage ?? null;
  turn.usage.input_tokens += usage.input;
  turn.usage.cached_tokens += usage.cacheRead;
  turn.usage.output_tokens += usage.output;
  // Cut off on the assistant turn that would launch the next tool batch, so no
  // tool call beyond the limit is ever reported to Go.
  if (turn.turns >= turn.maxTurns && stopReason === "toolUse") {
    turn.maxTurnsHit = true;
    abortTurn();
  }
}

function endTurn(current: Turn, stopReason: TurnStopReason): void {
  send({ v: 1, type: "turn_end", req_id: current.reqId, stop_reason: stopReason, usage: current.usage });
}

async function runPrompt(frame: PromptFrame, current: Turn): Promise<void> {
  let thrown: unknown = null;
  try {
    await sessionState?.session.prompt(frame.text, { expandPromptTemplates: false });
  } catch (error) {
    thrown = error;
  }
  if (turn !== current) return; // shutdown already released this turn
  turn = null;
  if (current.cancelled || current.maxTurnsHit) return endTurn(current, current.cancelled ? "cancelled" : "max_turns");
  if (thrown !== null || current.lastStop === "error") {
    const failure = thrown ?? current.lastError ?? "model request failed";
    return sendError(current.reqId, httpStatus(failure) === 429 ? "MODEL_HTTP_429" : "MODEL_ERROR", describe(failure));
  }
  const stop = current.lastStop === "length" ? "max_tokens" : current.lastStop === "aborted" ? "cancelled" : "end_turn";
  endTurn(current, stop);
}

function handlePrompt(frame: PromptFrame): void {
  if (sessionState === null) return sendError(frame.req_id, "NOT_INITIALIZED", "init must succeed before prompt");
  if (turn !== null) return sendError(frame.req_id, "ALREADY_RUNNING", `turn "${turn.reqId}" is still running`);
  turn = {
    reqId: frame.req_id, maxTurns: frame.max_turns, turns: 0,
    usage: { input_tokens: 0, cached_tokens: 0, output_tokens: 0 },
    lastStop: null, lastError: null, cancelled: false, maxTurnsHit: false,
  };
  // A rejection here means the turn bookkeeping itself is broken, so fail fast.
  void runPrompt(frame, turn).catch(failFast);
}

function handleCancel(): void {
  if (turn === null) return;
  turn.cancelled = true;
  bridge.cancelPending();
  abortTurn();
}

async function handleInit(frame: InitFrame): Promise<void> {
  const builtin = frame.allowed_tools.find((name) => BUILTIN_TOOLS.has(name));
  // Re-enabling a built-in name would hand the model the real disk/shell tool.
  if (builtin !== undefined) {
    return sendError(frame.req_id, "TOOL_NOT_ALLOWED", `"${builtin}" is a built-in Pi tool and cannot be proxied`);
  }
  if (turn !== null) return sendError(frame.req_id, "ALREADY_RUNNING", `turn "${turn.reqId}" is still running`);
  bridge.cancelPending();
  sessionState?.dispose();
  sessionState = null;
  try {
    sessionState = await openSession(frame);
  } catch (error) {
    sendError(frame.req_id, "INIT_FAILED", describe(error));
  }
}

function onLine(line: string): void {
  if (line.trim() === "") return;
  const parsed = parseClientFrame(line);
  if (!parsed.ok) return sendError(parsed.req_id, parsed.code, parsed.message);
  const frame = parsed.frame;
  if (frame.type === "tool_result") {
    if (!bridge.resolve(frame)) log(`ignored tool_result for unknown call_id "${frame.call_id}"`);
  } else if (frame.type === "shutdown") {
    void shutdown().catch(failFast);
  } else {
    commands = commands
      .then(() => (frame.type === "init" ? handleInit(frame) : frame.type === "prompt" ? handlePrompt(frame) : handleCancel()))
      .catch(failFast);
  }
}

/** Byte-framed JSONL reader. A line is reported as FRAME_TOO_LARGE the moment it exceeds the cap, and the rest of it is dropped. */
function readStdinLines(onEnd: () => void): void {
  let chunks: Buffer[] = [];
  let size = 0;
  let skipping = false;
  const dispatch = (): void => {
    const line = skipping ? "" : Buffer.concat(chunks).toString("utf8");
    chunks = [];
    size = 0;
    skipping = false;
    onLine(line);
  };
  process.stdin.on("data", (chunk: Buffer) => {
    let start = 0;
    while (start < chunk.length) {
      const newline = chunk.indexOf(0x0a, start);
      const end = newline === -1 ? chunk.length : newline;
      if (!skipping) {
        chunks.push(chunk.subarray(start, end));
        size += end - start;
        if (size > MAX_FRAME_BYTES) {
          chunks = [];
          skipping = true;
          sendError(null, "FRAME_TOO_LARGE", `line exceeds ${MAX_FRAME_BYTES} bytes`);
        }
      }
      if (newline === -1) return;
      dispatch();
      start = newline + 1;
    }
  });
  process.stdin.on("end", () => {
    if (skipping || chunks.length > 0) dispatch();
    onEnd();
  });
}

// A broken stdin means the parent is gone: handled exactly like EOF.
process.stdin.on("error", () => void shutdown().catch(failFast));

send({ v: 1, type: "ready", sdk_version: SDK_VERSION, pid: process.pid });
readStdinLines(() => void shutdown().catch(failFast));
