import assert from "node:assert/strict";
import { test } from "node:test";
import type { TaskEvent } from "../src/lib/events.ts";
import { followTask } from "../src/lib/follow.ts";

/** 真实使用中间隔是秒级；测试里调小，只验证策略本身。 */
const timing = { retryDelayMs: 2, giveUpAfterMs: 200 };

/** emitTo 模拟服务端推来一帧事件。 */
function emitTo(emit: (event: TaskEvent) => void, taskID: string, seq: number): void {
  emit({ task_id: taskID, seq, kind: "text_delta", payload: "t" + seq });
}

test("连接正常时读到任务结束，不需要重连", async () => {
  const cursors: number[] = [];
  const seen: number[] = [];
  let settledChecks = 0;
  await followTask(
    4,
    {
      signal: new AbortController().signal,
      open: async (afterSeq, emit) => {
        cursors.push(afterSeq);
        emitTo(emit, "t1", 5);
        emitTo(emit, "t1", 6);
      },
      isSettled: async () => {
        settledChecks++;
        return false;
      },
      timing,
    },
    (event) => seen.push(event.seq),
    () => assert.fail("a healthy stream must not report reconnecting"),
  );
  assert.deepEqual(cursors, [4]);
  assert.deepEqual(seen, [5, 6]);
  assert.equal(settledChecks, 0);
});

test("连接中断而任务仍在进行：接着上次的序号续读，事件不丢", async () => {
  const cursors: number[] = [];
  const seen: number[] = [];
  const reconnecting: boolean[] = [];
  let attempt = 0;
  await followTask(
    1,
    {
      signal: new AbortController().signal,
      open: async (afterSeq, emit) => {
        cursors.push(afterSeq);
        attempt++;
        if (attempt === 1) {
          emitTo(emit, "t1", 2);
          emitTo(emit, "t1", 3);
          throw new Error("socket hang up");
        }
        emitTo(emit, "t1", 3); // 续读从 3 之后开始才会重放；重放里的重复序号由订阅方去重
        emitTo(emit, "t1", 4);
      },
      isSettled: async () => false,
      timing,
    },
    (event) => seen.push(event.seq),
    (on) => reconnecting.push(on),
  );
  assert.deepEqual(cursors, [1, 3], "the retry must resume after the last event that arrived");
  assert.deepEqual(seen, [2, 3, 3, 4]);
  assert.deepEqual(reconnecting, [true, false]);
});

test("中断后发现任务已经结束：不再重连，界面会从历史里读到终态", async () => {
  let opened = 0;
  await followTask(
    1,
    {
      signal: new AbortController().signal,
      open: async () => {
        opened++;
        throw new Error("connection reset");
      },
      isSettled: async () => true,
      timing,
    },
    () => undefined,
    () => undefined,
  );
  assert.equal(opened, 1);
});

test("判断不了任务状态（读历史失败）时按仍在进行处理，继续重连", async () => {
  let opened = 0;
  let settledChecks = 0;
  await followTask(
    1,
    {
      signal: new AbortController().signal,
      open: async () => {
        opened++;
        throw new Error("connection reset");
      },
      isSettled: async () => {
        settledChecks++;
        if (settledChecks === 1) {
          throw new Error("backend unreachable");
        }
        return false;
      },
      timing,
    },
    () => undefined,
    () => undefined,
  ).catch(() => undefined);
  assert.ok(opened >= 2, `expected the stream to be retried, got ${opened} attempt(s)`);
});

test("一直连不上：过了期限就放弃，并抛出最后一次的错误", async () => {
  let opened = 0;
  await assert.rejects(
    followTask(
      1,
      {
        signal: new AbortController().signal,
        open: async () => {
          opened++;
          throw new Error("refused (attempt " + opened + ")");
        },
        isSettled: async () => false,
        timing,
      },
      () => undefined,
      () => undefined,
    ),
    /refused \(attempt \d+\)/,
  );
  assert.ok(opened >= 2, `expected several attempts before giving up, got ${opened}`);
});

test("等待重连时被取消：立刻结束，不再订阅", async () => {
  const controller = new AbortController();
  let opened = 0;
  const reconnecting: boolean[] = [];
  const started = Date.now();
  await assert.rejects(
    followTask(
      1,
      {
        signal: controller.signal,
        open: async () => {
          opened++;
          throw new Error("socket hang up");
        },
        isSettled: async () => {
          controller.abort();
          return false;
        },
        timing: { retryDelayMs: 60_000, giveUpAfterMs: 120_000 },
      },
      () => undefined,
      (on) => reconnecting.push(on),
    ),
    { name: "AbortError" },
  );
  assert.ok(Date.now() - started < 5_000, "cancelling must not wait for the reconnect delay");
  assert.equal(opened, 1);
  assert.deepEqual(reconnecting, [true, false]);
});
