import assert from "node:assert/strict";
import { test } from "node:test";
import { readTurn } from "../src/lib/turns.ts";

test("readTurn 折叠提问、工具调用配对（含拒绝）与流式文本", () => {
  const view = readTurn({
    task_id: "t1",
    state: "completed",
    events: [
      { seq: 1, kind: "prompt", text: "检查 @hello.txt 和 .env" },
      { seq: 2, kind: "tool_call", text: JSON.stringify({ call_id: "c1", tool: "read_file", path: "hello.txt", start_line: 1, end_line: 20 }) },
      { seq: 3, kind: "tool_result", text: JSON.stringify({ call_id: "c1", tool: "read_file", ok: true, bytes: 24, truncated: false }) },
      { seq: 4, kind: "tool_call", text: JSON.stringify({ call_id: "c2", tool: "read_file", path: ".env" }) },
      { seq: 5, kind: "tool_result", text: JSON.stringify({ call_id: "c2", tool: "read_file", ok: false, bytes: 0, reason: "workspace: path denied" }) },
      { seq: 6, kind: "text_delta", text: "已读取 " },
      { seq: 7, kind: "text_delta", text: "hello.txt" },
      { seq: 8, kind: "finished", text: "end_turn" },
    ],
  });
  assert.equal(view.prompt, "检查 @hello.txt 和 .env");
  assert.equal(view.answer, "已读取 hello.txt");
  assert.equal(view.tone, "ok");
  assert.equal(view.tools.length, 2);
  assert.deepEqual(view.tools[0], {
    callId: "c1",
    tool: "read_file",
    path: "hello.txt",
    startLine: 1,
    endLine: 20,
    status: "ok",
    bytes: 24,
    truncated: false,
    reason: "",
  });
  assert.equal(view.tools[1]?.status, "denied");
  assert.equal(view.tools[1]?.reason, "workspace: path denied");
});

test("readTurn 识别进行中工具调用与失败错误码", () => {
  const running = readTurn({
    task_id: "t2",
    state: "running",
    events: [
      { seq: 1, kind: "prompt", text: "hi" },
      { seq: 2, kind: "tool_call", text: JSON.stringify({ call_id: "c1", tool: "list_dir", path: "." }) },
    ],
  });
  assert.equal(running.tone, "run");
  assert.equal(running.tools[0]?.status, "running");

  const failed = readTurn({
    task_id: "t3",
    state: "failed",
    events: [{ seq: 2, kind: "error", text: "MODEL_HTTP_429" }],
  });
  assert.equal(failed.tone, "bad");
  assert.equal(failed.failureCode, "MODEL_HTTP_429");
});

test("readTurn：已经结束的一轮里没等到结果的读取，不能显示成读取成功", () => {
  const view = readTurn({
    task_id: "t4",
    state: "cancelled",
    events: [
      { seq: 1, kind: "prompt", text: "读文件" },
      { seq: 2, kind: "tool_call", text: JSON.stringify({ call_id: "c1", tool: "read_file", path: "hello.txt" }) },
      { seq: 3, kind: "finished", text: "interrupted" },
    ],
  });
  assert.equal(view.tools[0]?.status, "unreturned");
  assert.equal(view.tone, "warn");
  assert.equal(view.finishReason, "interrupted");
});
