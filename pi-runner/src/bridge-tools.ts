/**
 * Proxy custom tools for pi-runner.
 *
 * Every tool exposed to the model is a thin JSONL bridge: execute() emits a
 * `tool_call` frame on stdout and stays pending until the Go host answers
 * with a matching `tool_result` frame. Nothing here touches the filesystem,
 * spawns processes, or performs network I/O.
 */
import { defineTool, type ToolDefinition } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";
import type { ToolCallFrame, ToolResultFrame } from "./protocol.js";

export interface ProxyToolBridgeOptions {
  emit: (frame: ToolCallFrame) => void;
  getReqId: () => string;
}

interface ProxyToolResult {
  content: [{ type: "text"; text: string }];
  details: Record<string, never>;
  isError?: boolean;
}

interface PendingCall {
  finish: (frame: ToolResultFrame) => void;
}

function isArgsObject(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function toToolResult(frame: ToolResultFrame): ProxyToolResult {
  if (frame.ok) {
    return { content: [{ type: "text", text: frame.content }], details: {} };
  }
  return {
    content: [{ type: "text", text: frame.content.length > 0 ? frame.content : "Tool execution failed" }],
    details: {},
    isError: true,
  };
}

export class ProxyToolBridge {
  private readonly pending = new Map<string, PendingCall>();
  private readonly emit: (frame: ToolCallFrame) => void;
  private readonly getReqId: () => string;
  private sequence = 0;

  constructor(options: ProxyToolBridgeOptions) {
    this.emit = options.emit;
    this.getReqId = options.getReqId;
  }

  createTools(toolNames: readonly string[]): ToolDefinition[] {
    return toolNames.map((name) =>
      defineTool({
        name,
        label: name,
        description: `Proxy tool "${name}". The Yuanjian host validates and executes this call.`,
        parameters: Type.Object({}, { additionalProperties: true }),
        execute: (toolCallId, params, signal) => this.invoke(name, toolCallId, params, signal),
      }),
    );
  }

  /** Delivers a Go `tool_result` frame to the suspended tool call, if any. */
  resolveToolResult(frame: ToolResultFrame): boolean {
    const pending = this.pending.get(frame.call_id);
    if (pending === undefined) return false;
    pending.finish(frame);
    return true;
  }

  /** Fails every suspended tool call so the agent loop can settle. */
  cancelPending(reason = "Tool call cancelled"): void {
    for (const [callId, pending] of [...this.pending]) {
      pending.finish({ v: 1, type: "tool_result", call_id: callId, ok: false, content: reason });
    }
  }

  private uniqueCallId(toolCallId: string): string {
    const base =
      typeof toolCallId === "string" && toolCallId.length > 0 ? toolCallId : `call_${++this.sequence}`;
    let candidate = base;
    let suffix = 1;
    while (this.pending.has(candidate)) {
      candidate = `${base}#${suffix}`;
      suffix += 1;
    }
    return candidate;
  }

  private invoke(
    toolName: string,
    toolCallId: string,
    params: unknown,
    signal: AbortSignal | undefined,
  ): Promise<ProxyToolResult> {
    return new Promise<ProxyToolResult>((resolve) => {
      const callId = this.uniqueCallId(toolCallId);
      let settled = false;
      const finish = (frame: ToolResultFrame): void => {
        if (settled) return;
        settled = true;
        signal?.removeEventListener("abort", onAbort);
        this.pending.delete(callId);
        resolve(toToolResult(frame));
      };
      const onAbort = (): void => {
        finish({ v: 1, type: "tool_result", call_id: callId, ok: false, content: "Tool call cancelled" });
      };

      if (signal?.aborted === true) {
        onAbort();
        return;
      }
      signal?.addEventListener("abort", onAbort, { once: true });
      this.pending.set(callId, { finish });
      this.emit({
        v: 1,
        type: "tool_call",
        req_id: this.getReqId(),
        call_id: callId,
        tool: toolName,
        args: isArgsObject(params) ? params : {},
      });
    });
  }
}
