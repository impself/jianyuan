/**
 * Go-provided proxy tools. Each execute() only reports the call on stdout and
 * waits for Go's `tool_result`; no filesystem, process or network access
 * happens inside pi-runner.
 */
import type { AgentToolResult, ToolDefinition } from "@earendil-works/pi-coding-agent";
import { Type } from "typebox";
import type { ToolCallFrame, ToolResultFrame } from "./protocol.js";

const cancelled = (callId: string): ToolResultFrame => ({ v: 1, type: "tool_result", call_id: callId, ok: false, content: "Tool call cancelled" });

const graphTraversal = Type.Object({
  symbol_ref: Type.String({ minLength: 1, description: "Exact symbol_ref returned by find_symbol." }),
  max_depth: Type.Optional(Type.Integer({ minimum: 1, maximum: 8, description: "Maximum number of call hops. Defaults to 1." })),
}, { additionalProperties: false });

const workspaceTools = new Map([
  ["read_file", {
    description: "Read a text file in the selected project. Optionally restrict the inclusive line range.",
    parameters: Type.Object({
      path: Type.String({ minLength: 1, description: "File path relative to the selected project root." }),
      start_line: Type.Optional(Type.Integer({ minimum: 0, description: "First line, starting at 1. Omit or use 0 to start at the beginning." })),
      end_line: Type.Optional(Type.Integer({ minimum: 0, description: "Last line, inclusive. Omit or use 0 to read to the end." })),
    }, { additionalProperties: false }),
  }],
  ["list_dir", {
    description: "List accessible entries in a directory in the selected project.",
    parameters: Type.Object({
      path: Type.String({ minLength: 1, description: "Directory path relative to the selected project root. Use . for the root." }),
    }, { additionalProperties: false }),
  }],
  ["get_callers", {
    description: "Trace incoming static call edges in the current project revision. Confidence describes the static evidence; dynamic calls may be missing.",
    parameters: graphTraversal,
  }],
  ["get_callees", {
    description: "Trace outgoing static call edges in the current project revision. Confidence describes the static evidence; dynamic calls may be missing.",
    parameters: graphTraversal,
  }],
  ["find_symbol", {
    description: "Search the current project revision for symbols by name or reference. Static reachability is evidence for navigation and never authorizes code deletion.",
    parameters: Type.Object({
      query: Type.String({ minLength: 1, description: "Case-insensitive symbol name or reference substring." }),
      limit: Type.Optional(Type.Integer({ minimum: 1, maximum: 100, description: "Maximum results. Defaults to 25." })),
    }, { additionalProperties: false }),
  }],
  ["find_reusable_symbols", {
    description: "Search existing non-deprecated functions/classes in the current project revision to reuse before writing new helpers.",
    parameters: Type.Object({
      intent: Type.String({ minLength: 1, description: "Short description or keywords of the helper/logic you need to reuse." }),
      target_dir: Type.Optional(Type.String({ description: "Optional project-relative directory to prioritize nearby helpers." })),
      limit: Type.Optional(Type.Integer({ minimum: 1, maximum: 50, description: "Maximum results (1..50). Defaults to 10." })),
    }, { additionalProperties: false }),
  }],
  ["read_code_slice", {
    description: "Read a bounded line slice from an authorized project file at the locked revision. Omit line bounds to read the whole file.",
    parameters: Type.Object({
      path: Type.String({ minLength: 1, description: "Project-relative file path." }),
      start_line: Type.Optional(Type.Integer({ minimum: 0, description: "Inclusive start line (1-based). Omit or use 0 to start at line 1." })),
      end_line: Type.Optional(Type.Integer({ minimum: 0, description: "Inclusive end line (1-based). Omit or use 0 to read to the end." })),
    }, { additionalProperties: false }),
  }],
  ["search_code", {
    description: "Search authorized project source files for a plain substring or identifier.",
    parameters: Type.Object({
      query: Type.String({ minLength: 1, description: "Case-insensitive literal search text." }),
      limit: Type.Optional(Type.Integer({ minimum: 1, maximum: 50, description: "Maximum matching lines." })),
    }, { additionalProperties: false }),
  }],
  ["read_business_doc", {
    description: "Read the project's attached L3 business constraints document for this audit item.",
    parameters: Type.Object({}, { additionalProperties: false }),
  }],
  ["write_worktree_file", {
    description: "Create or overwrite a text file inside the task's isolated worktree. The user's original workspace is not modified until approved.",
    parameters: Type.Object({
      path: Type.String({ minLength: 1, description: "File path relative to the project root." }),
      content: Type.String({ description: "Full UTF-8 file content to write." }),
    }, { additionalProperties: false }),
  }],
  ["edit_worktree_file", {
    description: "Replace one exact text snippet inside an existing file in the task's isolated worktree. Fails if old_text is missing or matches more than once.",
    parameters: Type.Object({
      path: Type.String({ minLength: 1, description: "File path relative to the project root." }),
      old_text: Type.String({ minLength: 1, description: "Exact existing text to replace (must occur once)." }),
      new_text: Type.String({ description: "Replacement UTF-8 text." }),
    }, { additionalProperties: false }),
  }],
] satisfies [string, Pick<ToolDefinition, "description" | "parameters">][]);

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
      ...(workspaceTools.get(name) ?? {
        description: `Yuanjian proxy tool "${name}". The host validates and executes the call.`,
        parameters: Type.Object({}, { additionalProperties: true }),
      }),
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
