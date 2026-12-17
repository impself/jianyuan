/**
 * v=1 JSONL protocol frames between Go piworker and pi-runner.
 * Wire contract: docs/specs/03-运行时协议与隔离执行.md section 2.3.
 * One UTF-8 JSON object per line; a single line must never exceed 4 MiB.
 */

export const PROTOCOL_VERSION = 1;
export const SDK_VERSION = "1.10.0";
export const MAX_FRAME_BYTES = 4 * 1024 * 1024;

/** Pi built-in disk/shell tools that pi-runner must never expose as built-ins. */
export const BUILTIN_TOOL_NAMES: readonly string[] = [
  "read",
  "bash",
  "edit",
  "write",
  "grep",
  "find",
  "ls",
  "powershell",
];

/** Go -> pi-runner frames (stdin). */

export interface InitFrame {
  v: 1;
  type: "init";
  req_id: string;
  session_id: string;
  pi_session_file: string;
  role: string;
  model: string;
  proxy_url: string;
  allowed_tools: string[];
  system_prompt: string;
}

export interface PromptFrame {
  v: 1;
  type: "prompt";
  req_id: string;
  text: string;
  max_turns: number;
}

export interface ToolResultFrame {
  v: 1;
  type: "tool_result";
  call_id: string;
  ok: boolean;
  content: string;
  artifact_id?: string | null;
  truncated?: boolean;
}

export interface CancelFrame {
  v: 1;
  type: "cancel";
  req_id: string;
}

export interface ShutdownFrame {
  v: 1;
  type: "shutdown";
  req_id: string;
}

export type ClientFrame = InitFrame | PromptFrame | ToolResultFrame | CancelFrame | ShutdownFrame;

/** pi-runner -> Go frames (stdout). */

export interface ReadyFrame {
  v: 1;
  type: "ready";
  sdk_version: string;
  pid: number;
}

export interface TextDeltaFrame {
  v: 1;
  type: "text_delta";
  req_id: string;
  delta: string;
}

export interface ToolCallFrame {
  v: 1;
  type: "tool_call";
  req_id: string;
  call_id: string;
  tool: string;
  args: Record<string, unknown>;
}

export interface Usage {
  input_tokens: number;
  cached_tokens: number;
  output_tokens: number;
}

export type TurnStopReason = "end_turn" | "max_tokens" | "max_turns" | "cancelled" | "error";

export interface TurnEndFrame {
  v: 1;
  type: "turn_end";
  req_id: string;
  stop_reason: TurnStopReason;
  usage: Usage;
}

export interface ErrorFrame {
  v: 1;
  type: "error";
  req_id: string | null;
  code: string;
  message: string;
}

export type ServerFrame = ReadyFrame | TextDeltaFrame | ToolCallFrame | TurnEndFrame | ErrorFrame;

/** Protocol error codes emitted in ErrorFrame.code. */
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
  | { ok: false; code: ErrorCode; message: string; req_id: string | null };

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function invalid(message: string, req_id: unknown = null): ParseResult {
  return {
    ok: false,
    code: "INVALID_FRAME",
    message,
    req_id: typeof req_id === "string" ? req_id : null,
  };
}

function hasStringFields(value: Record<string, unknown>, fields: readonly string[]): string | null {
  for (const field of fields) {
    if (typeof value[field] !== "string") {
      return field;
    }
  }
  return null;
}

/** Parses and validates one stdin line. Wire input is untrusted: validate every field used. */
export function parseClientFrame(line: string): ParseResult {
  let parsed: unknown;
  try {
    parsed = JSON.parse(line);
  } catch (error) {
    return { ok: false, code: "INVALID_JSON", message: `invalid JSON: ${String(error)}`, req_id: null };
  }
  if (!isRecord(parsed)) {
    return invalid("frame must be a JSON object");
  }
  if (parsed.v !== PROTOCOL_VERSION) {
    return invalid(`unsupported protocol version: ${String(parsed.v)}`, parsed.req_id);
  }
  const reqId = parsed.req_id;
  switch (parsed.type) {
    case "init": {
      const missing = hasStringFields(parsed, [
        "req_id",
        "session_id",
        "pi_session_file",
        "role",
        "model",
        "proxy_url",
        "system_prompt",
      ]);
      if (missing !== null) return invalid(`missing or invalid string field: ${missing}`, reqId);
      const tools = parsed.allowed_tools;
      if (!Array.isArray(tools) || tools.some((tool) => typeof tool !== "string" || tool.length === 0)) {
        return invalid("allowed_tools must be an array of non-empty strings", reqId);
      }
      const names = tools as string[];
      if (new Set(names).size !== names.length) return invalid("allowed_tools contains duplicate tool names", reqId);
      return {
        ok: true,
        frame: {
          v: 1,
          type: "init",
          req_id: parsed.req_id as string,
          session_id: parsed.session_id as string,
          pi_session_file: parsed.pi_session_file as string,
          role: parsed.role as string,
          model: parsed.model as string,
          proxy_url: parsed.proxy_url as string,
          allowed_tools: names,
          system_prompt: parsed.system_prompt as string,
        },
      };
    }
    case "prompt": {
      const missing = hasStringFields(parsed, ["req_id", "text"]);
      if (missing !== null) return invalid(`missing or invalid string field: ${missing}`, reqId);
      const maxTurns = parsed.max_turns;
      if (typeof maxTurns !== "number" || !Number.isInteger(maxTurns) || maxTurns < 0) {
        return invalid("max_turns must be a non-negative integer", reqId);
      }
      return {
        ok: true,
        frame: {
          v: 1,
          type: "prompt",
          req_id: parsed.req_id as string,
          text: parsed.text as string,
          max_turns: maxTurns,
        },
      };
    }
    case "tool_result": {
      const missing = hasStringFields(parsed, ["call_id", "content"]);
      if (missing !== null) return invalid(`missing or invalid string field: ${missing}`, reqId);
      if (typeof parsed.ok !== "boolean") return invalid("ok must be a boolean", reqId);
      const artifactId = parsed.artifact_id;
      if (artifactId !== undefined && artifactId !== null && typeof artifactId !== "string") {
        return invalid("artifact_id must be a string or null", reqId);
      }
      const truncated = parsed.truncated;
      if (truncated !== undefined && typeof truncated !== "boolean") {
        return invalid("truncated must be a boolean", reqId);
      }
      return {
        ok: true,
        frame: {
          v: 1,
          type: "tool_result",
          call_id: parsed.call_id as string,
          ok: parsed.ok,
          content: parsed.content as string,
          ...(artifactId !== undefined ? { artifact_id: artifactId } : {}),
          ...(truncated !== undefined ? { truncated } : {}),
        },
      };
    }
    case "cancel":
    case "shutdown": {
      const missing = hasStringFields(parsed, ["req_id"]);
      if (missing !== null) return invalid(`missing or invalid string field: ${missing}`, reqId);
      return {
        ok: true,
        frame: { v: 1, type: parsed.type, req_id: parsed.req_id as string },
      };
    }
    default:
      return invalid(`unknown frame type: ${String(parsed.type)}`, reqId);
  }
}
