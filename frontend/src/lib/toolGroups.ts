import type { ToolTrace } from "./turns";

export interface ToolSummary {
  total: number;
  ok: number;
  denied: number;
  running: number;
  unreturned: number;
  totalBytes: number;
  truncated: number;
}

/** summarizeTools 聚合一轮问答里的工具调用统计，用于默认折叠的摘要条。 */
export function summarizeTools(tools: readonly ToolTrace[]): ToolSummary {
  let ok = 0;
  let denied = 0;
  let running = 0;
  let unreturned = 0;
  let totalBytes = 0;
  let truncated = 0;
  for (const trace of tools) {
    if (trace.status === "ok") ok += 1;
    else if (trace.status === "denied") denied += 1;
    else if (trace.status === "running") running += 1;
    else unreturned += 1;
    totalBytes += trace.bytes;
    if (trace.truncated) truncated += 1;
  }
  return { total: tools.length, ok, denied, running, unreturned, totalBytes, truncated };
}

/** traceTargetLabel 生成紧凑的“路径:行号”标签。 */
export function traceTargetLabel(trace: ToolTrace): string {
  if (trace.path === "") {
    return "";
  }
  if (trace.startLine > 0) {
    return `${trace.path}:${trace.startLine}${trace.endLine >= trace.startLine ? `-${trace.endLine}` : ""}`;
  }
  return trace.path;
}
