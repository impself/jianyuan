import type { ChatTurn } from "../../bindings/yuanjian/internal/app";

type Tone = "run" | "ok" | "warn" | "bad";

export interface ToolTrace {
  callId: string;
  tool: string;
  path: string;
  startLine: number;
  endLine: number;
  /** running：这一轮还在进行；unreturned：这一轮已经结束，但这次读取没有等到结果（例如应用被强行关闭）。 */
  status: "running" | "ok" | "denied" | "unreturned";
  bytes: number;
  truncated: boolean;
  reason: string;
}

export interface TurnView {
  prompt: string;
  tools: ToolTrace[];
  answer: string;
  tone: Tone;
  failureCode: string | null;
  finishReason: string | null;
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function parseJSONRecord(raw: string): Record<string, unknown> | null {
  try {
    const parsed: unknown = JSON.parse(raw);
    return isRecord(parsed) ? parsed : null;
  } catch {
    return null;
  }
}

function strField(obj: Record<string, unknown>, key: string): string {
  const val = obj[key];
  return typeof val === "string" ? val : "";
}

function numField(obj: Record<string, unknown>, key: string): number {
  const val = obj[key];
  return typeof val === "number" && Number.isFinite(val) ? val : 0;
}

/** readTurn 把一次问答的事件折叠成提问、工具轨迹、回答与结果元信息。 */
export function readTurn(turn: ChatTurn): TurnView {
  const events = turn.events ?? [];
  const prompt = events.find((event) => event.kind === "prompt")?.text ?? "";
  const answer = events
    .filter((event) => event.kind === "text_delta")
    .map((event) => event.text)
    .join("");

  const tools: ToolTrace[] = [];
  const byCallId = new Map<string, ToolTrace>();

  for (const event of events) {
    if (event.kind === "tool_call") {
      const obj = parseJSONRecord(event.text);
      const callId = obj ? strField(obj, "call_id") : "";
      const trace: ToolTrace = {
        callId,
        tool: obj ? strField(obj, "tool") || "tool" : event.text,
        path: obj ? strField(obj, "path") : "",
        startLine: obj ? numField(obj, "start_line") : 0,
        endLine: obj ? numField(obj, "end_line") : 0,
        status: turn.state === "running" ? "running" : "unreturned",
        bytes: 0,
        truncated: false,
        reason: "",
      };
      tools.push(trace);
      if (callId !== "") {
        byCallId.set(callId, trace);
      }
    } else if (event.kind === "tool_result") {
      const obj = parseJSONRecord(event.text);
      if (obj === null) continue;
      const callId = strField(obj, "call_id");
      const target = callId !== "" ? byCallId.get(callId) : undefined;
      const ok = obj["ok"] === true;
      const bytes = numField(obj, "bytes");
      const truncated = obj["truncated"] === true;
      const reason = strField(obj, "reason");
      if (target !== undefined) {
        target.status = ok ? "ok" : "denied";
        target.bytes = bytes;
        target.truncated = truncated;
        target.reason = reason;
      } else {
        tools.push({
          callId,
          tool: strField(obj, "tool") || "tool",
          path: "",
          startLine: 0,
          endLine: 0,
          status: ok ? "ok" : "denied",
          bytes,
          truncated,
          reason,
        });
      }
    }
  }

  const failure = events.find((event) => event.kind === "error");
  const finished = events.find((event) => event.kind === "finished");
  if (turn.state === "running") {
    return { prompt, tools, answer, tone: "run", failureCode: null, finishReason: null };
  }
  if (failure !== undefined) {
    return { prompt, tools, answer, tone: "bad", failureCode: failure.text, finishReason: null };
  }
  switch (turn.state) {
    case "completed":
      return { prompt, tools, answer, tone: "ok", failureCode: null, finishReason: finished?.text ?? "end_turn" };
    case "partial":
      return { prompt, tools, answer, tone: "warn", failureCode: null, finishReason: finished?.text ?? null };
    case "cancelled":
      return { prompt, tools, answer, tone: "warn", failureCode: null, finishReason: finished?.text ?? "cancelled" };
    default:
      return { prompt, tools, answer, tone: "bad", failureCode: "", finishReason: null };
  }
}
