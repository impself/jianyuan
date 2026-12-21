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

test("readTurn 汇总 thinking_delta 并正确判定流式思考状态", () => {
  const thinkingNow = readTurn({
    task_id: "t5",
    state: "running",
    events: [
      { seq: 1, kind: "prompt", text: "分析代码" },
      { seq: 2, kind: "thinking_delta", text: "先看入口，" },
      { seq: 3, kind: "thinking_delta", text: "再查依赖。" },
    ],
  });
  assert.equal(thinkingNow.thinking, "先看入口，再查依赖。");
  assert.equal(thinkingNow.isThinking, true);

  const answering = readTurn({
    task_id: "t6",
    state: "running",
    events: [
      { seq: 1, kind: "prompt", text: "分析代码" },
      { seq: 2, kind: "thinking_delta", text: "分析完毕" },
      { seq: 3, kind: "text_delta", text: "结论如下" },
    ],
  });
  assert.equal(answering.thinking, "分析完毕");
  assert.equal(answering.answer, "结论如下");
  assert.equal(answering.isThinking, false);
});

test("readTurn 兼容正文开头 <think> 标签（含流式未闭合）", () => {
  const open = readTurn({
    task_id: "t7",
    state: "running",
    events: [{ seq: 1, kind: "text_delta", text: "<think>正在推理…" }],
  });
  assert.equal(open.thinking, "正在推理…");
  assert.equal(open.answer, "");
  assert.equal(open.isThinking, true);

  const closed = readTurn({
    task_id: "t8",
    state: "completed",
    events: [{ seq: 1, kind: "text_delta", text: "<think>步骤一</think>\n\n最终回复" }],
  });
  assert.equal(closed.thinking, "步骤一");
  assert.equal(closed.answer, "最终回复");
  assert.equal(closed.isThinking, false);
});
