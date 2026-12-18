/**
 * Go-provided proxy tools. Each execute() only reports the call on stdout and
 * waits for Go's `tool_result`; no filesystem, process or network access
 * happens inside pi-runner.
 */
import type { AgentToolResult, ToolDefinition } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";
import type { ToolCallFrame, ToolResultFrame } from "./protocol.js";

const cancelled = (callId: string): ToolResultFrame => ({ v: 1, type: "tool_result", call_id: callId, ok: false, content: "Tool call cancelled" });

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

export class ProxyToolBridge {
  private readonly pending = new Map<string, (result: ToolResultFrame) => void>();
  private readonly emit: (frame: ToolCallFrame) => void;
  private readonly currentReqId: () => string;

  constructor(emit: (frame: ToolCallFrame) => void, currentReqId: () => string) {
    this.emit = emit;
    this.currentReqId = currentReqId;
  }

  createTools(names: readonly string[]): ToolDefinition[] {
    return names.map((name) => ({
      name,
      label: name,
      description: `Yuanjian proxy tool "${name}". The host validates and executes the call.`,
      parameters: Type.Object({}, { additionalProperties: true }),
      execute: (toolCallId, args, signal) => this.invoke(name, toolCallId, args, signal),
    }));
  }

  /** Settles the suspended call named by `frame.call_id`; false when no such call is pending. */
  resolve(frame: ToolResultFrame): boolean {
    const settle = this.pending.get(frame.call_id);
    if (settle === undefined) return false;
    settle(frame);
    return true;
  }

  /** Settles every suspended call as cancelled so the agent loop is never left waiting. */
  cancelPending(): void {
    for (const callId of [...this.pending.keys()]) this.resolve(cancelled(callId));
  }

  private invoke(tool: string, toolCallId: string, args: unknown, signal: AbortSignal | undefined): Promise<AgentToolResult> {
    return new Promise((resolve) => {
      // Providers reuse ids rarely, but two concurrent calls sharing one would collide in `pending`.
      const base = toolCallId.length > 0 ? toolCallId : "call";
      let callId = base;
      for (let n = 1; this.pending.has(callId); n += 1) callId = `${base}#${n}`;
      const settle = (result: ToolResultFrame): void => {
        signal?.removeEventListener("abort", onAbort);
        this.pending.delete(callId);
        resolve({
          content: [{ type: "text", text: result.ok ? result.content : `tool failed: ${result.content}` }],
          details: {},
          isError: !result.ok,
        });
      };
      const onAbort = (): void => settle(cancelled(callId));
      // An already-aborted signal never fires "abort", so release the call right away.
      if (signal?.aborted === true) return onAbort();
      this.pending.set(callId, settle);
      signal?.addEventListener("abort", onAbort, { once: true });
      this.emit({
        v: 1,
        type: "tool_call",
        req_id: this.currentReqId(),
        call_id: callId,
        tool,
        args: isRecord(args) ? args : {},
      });
    });
  }
}
