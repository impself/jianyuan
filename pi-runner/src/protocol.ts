/**
 * v=1 JSONL protocol between the Go piworker (stdin) and pi-runner (stdout).
 * Wire contract: docs/specs/03-运行时协议与隔离执行.md §2.3.
 * One UTF-8 JSON object per line; a line may hold at most MAX_FRAME_BYTES.
 */

export const PROTOCOL_VERSION = 1;
export const SDK_VERSION = "1.10.0";
export const MAX_FRAME_BYTES = 4 * 1024 * 1024;

/** Wire protocol Pi speaks to the proxy; decides which path is appended to proxy_url. */
export type ModelApi = "anthropic-messages" | "openai-completions";
/** Wire used when `init.api` is omitted (the frame shown in spec 03). */
export const DEFAULT_MODEL_API: ModelApi = "anthropic-messages";

/** Pi built-in disk/shell tools that pi-runner must never expose. */
export const BUILTIN_TOOL_NAMES: readonly string[] = ["read", "bash", "edit", "write", "grep", "find", "ls", "powershell"];

// --- Go -> pi-runner (stdin) -------------------------------------------------

export type InitFrame = {
  v: 1;
  type: "init";
  req_id: string;
  session_id: string;
  pi_session_file: string;
  role: string;
  model: string;
  /** Optional; omitted means anthropic-messages. The model name never selects the wire. */
  api?: ModelApi;
  proxy_url: string;
  /** Non-empty unique names; built-in Pi names are refused by pi-runner. */
  allowed_tools: string[];
  system_prompt: string;
};
/** `max_turns` is the assistant-turn budget of the run; values below 1 are rejected. */
export type PromptFrame = { v: 1; type: "prompt"; req_id: string; text: string; max_turns: number };
export type ToolResultFrame = {
  v: 1;
  type: "tool_result";
  call_id: string;
  ok: boolean;
  content: string;
  artifact_id?: string | null;
  truncated?: boolean;
};
export type CancelFrame = { v: 1; type: "cancel"; req_id: string };
export type ShutdownFrame = { v: 1; type: "shutdown"; req_id: string };

export type ClientFrame = InitFrame | PromptFrame | ToolResultFrame | CancelFrame | ShutdownFrame;

// --- pi-runner -> Go (stdout) ------------------------------------------------

export type ReadyFrame = { v: 1; type: "ready"; sdk_version: string; pid: number };
export type TextDeltaFrame = { v: 1; type: "text_delta"; req_id: string; delta: string };
export type ThinkingDeltaFrame = { v: 1; type: "thinking_delta"; req_id: string; delta: string };
export type ToolCallFrame = { v: 1; type: "tool_call"; req_id: string; call_id: string; tool: string; args: Record<string, unknown> };
export type Usage = { input_tokens: number; cached_tokens: number; output_tokens: number };
export type TurnStopReason = "end_turn" | "max_tokens" | "max_turns" | "cancelled" | "error";
export type TurnEndFrame = { v: 1; type: "turn_end"; req_id: string; stop_reason: TurnStopReason; usage: Usage };
export type ErrorFrame = { v: 1; type: "error"; req_id: string | null; code: ErrorCode; message: string };

export type ServerFrame = ReadyFrame | TextDeltaFrame | ThinkingDeltaFrame | ToolCallFrame | TurnEndFrame | ErrorFrame;

export type ErrorCode =
  | "INVALID_JSON"
  | "INVALID_FRAME"
  | "FRAME_TOO_LARGE"
  | "NOT_INITIALIZED"
  | "ALREADY_RUNNING"
  | "INIT_FAILED"
  | "TOOL_NOT_ALLOWED"
  | "MODEL_HTTP_429"
  | "MODEL_ERROR"
  | "INTERNAL_ERROR";

export type ParseResult =
  | { ok: true; frame: ClientFrame }
  | { ok: false; code: "INVALID_JSON" | "INVALID_FRAME"; message: string; req_id: string | null };

// --- inbound validation ------------------------------------------------------

type Kind = "string" | "number" | "boolean" | "string[]";
type KindOf<T> = T extends string[] ? "string[]" : T extends string ? "string" : T extends number ? "number" : T extends boolean ? "boolean" : never;

/** Required fields of a frame type; FIELDS is checked against it, so no field can slip in unvalidated. */
type RequiredFields<F> = { [K in keyof F as K extends "v" | "type" ? never : {} extends Pick<F, K> ? never : K]: KindOf<F[K]> };
type FieldTable = { [F in ClientFrame as F["type"]]: RequiredFields<F> } & Record<string, Readonly<Record<string, Kind>>>;

const FIELDS: FieldTable = {
  init: {
    req_id: "string",
    session_id: "string",
    pi_session_file: "string",
    role: "string",
    model: "string",
    proxy_url: "string",
    allowed_tools: "string[]",
    system_prompt: "string",
  },
  prompt: { req_id: "string", text: "string", max_turns: "number" },
  tool_result: { call_id: "string", ok: "boolean", content: "string" },
  cancel: { req_id: "string" },
  shutdown: { req_id: "string" },
};

class InvalidFrame extends Error {}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/** `allowed_tools` rule: non-empty names, no repeats. */
function isToolNameList(value: unknown): value is string[] {
  return Array.isArray(value) && value.every((item) => typeof item === "string" && item.length > 0) && new Set(value).size === value.length;
}

function hasKind(value: unknown, kind: Kind): boolean {
  if (kind === "string[]") return isToolNameList(value);
  return kind === "string" ? typeof value === "string" : typeof value === kind;
}

/** Narrows an untrusted JSON object to a ClientFrame, or throws InvalidFrame naming the first problem. */
function assertClientFrame(raw: Record<string, unknown>): asserts raw is ClientFrame {
  function fail(message: string): never {
    throw new InvalidFrame(message);
  }
  if (raw["v"] !== PROTOCOL_VERSION) fail(`unsupported protocol version: ${String(raw["v"])}`);
  const type = raw["type"];
  if (typeof type !== "string" || !Object.hasOwn(FIELDS, type)) fail(`unknown frame type: ${String(type)}`);
  for (const [field, kind] of Object.entries(FIELDS[type] ?? {})) {
    if (!hasKind(raw[field], kind)) fail(`${type}.${field} must be ${kind}`);
  }
  const api = raw["api"];
  if (type === "init" && api !== undefined && api !== "anthropic-messages" && api !== "openai-completions") {
    fail("init.api must be anthropic-messages or openai-completions");
  }
  const maxTurns = raw["max_turns"];
  if (type === "prompt" && (typeof maxTurns !== "number" || !Number.isInteger(maxTurns) || maxTurns < 1)) {
    fail("prompt.max_turns must be an integer of at least 1");
  }
  // Optional fields must still be well-typed when present; a bad value must not slip through unread.
  const artifactId = raw["artifact_id"];
  if (type === "tool_result" && artifactId !== undefined && artifactId !== null && typeof artifactId !== "string") {
    fail("tool_result.artifact_id must be a string or null");
  }
  if (type === "tool_result" && raw["truncated"] !== undefined && typeof raw["truncated"] !== "boolean") {
    fail("tool_result.truncated must be a boolean");
  }
}

function parseFrame(value: unknown): ClientFrame {
  if (!isRecord(value)) throw new InvalidFrame("frame must be a JSON object");
  assertClientFrame(value);
  return value;
}

/** Parses one stdin line. Every field pi-runner relies on is validated here before use. */
export function parseClientFrame(line: string): ParseResult {
  let value: unknown;
  try {
    value = JSON.parse(line);
  } catch (error) {
    return { ok: false, code: "INVALID_JSON", message: `line is not JSON: ${String(error)}`, req_id: null };
  }
  try {
    return { ok: true, frame: parseFrame(value) };
  } catch (error) {
    if (!(error instanceof InvalidFrame)) throw error;
    const reqId = isRecord(value) && typeof value["req_id"] === "string" ? value["req_id"] : null;
    return { ok: false, code: "INVALID_FRAME", message: error.message, req_id: reqId };
  }
}
