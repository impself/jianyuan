import assert from "node:assert/strict";
import { test } from "node:test";
import { summarizeTools, traceTargetLabel } from "../src/lib/toolGroups.ts";
import type { ToolTrace } from "../src/lib/turns.ts";

const sample: ToolTrace[] = [
  { callId: "1", tool: "read_file", path: "a.go", startLine: 10, endLine: 30, status: "ok", bytes: 512, truncated: false, reason: "" },
  { callId: "2", tool: "read_file", path: ".env", startLine: 0, endLine: 0, status: "denied", bytes: 0, truncated: false, reason: "path_denied" },
  { callId: "3", tool: "list_dir", path: "src", startLine: 0, endLine: 0, status: "running", bytes: 0, truncated: true, reason: "" },
];

test("summarizeTools 正确统计调用状态与总字节数", () => {
  assert.deepEqual(summarizeTools(sample), {
    total: 3,
    ok: 1,
    denied: 1,
    running: 1,
    unreturned: 0,
    totalBytes: 512,
    truncated: 1,
  });
});

test("traceTargetLabel 格式化路径与行号范围", () => {
  const first = sample[0];
  const second = sample[1];
  assert.ok(first !== undefined && second !== undefined);
  assert.equal(traceTargetLabel(first), "a.go:10-30");
  assert.equal(traceTargetLabel(second), ".env");
});
