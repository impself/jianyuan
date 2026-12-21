import { test, type TestContext } from "node:test";
import assert from "node:assert/strict";
import { streamExecutionLogs, streamTaskEvents, type ExecutionLogChunk, type TaskEvent } from "../src/lib/events.ts";

const encoder = new TextEncoder();

/**
 * 冒充事件流服务端：把 chunks 依次交给订阅方，并记下请求的地址、令牌和取消信号。
 * end 为 false 时数据发完也不关闭连接，这样才看得到订阅方主动取消。
 */
function serveEvents(t: TestContext, chunks: (string | Uint8Array)[], options: { status?: number; end?: boolean } = {}) {
  const requests: { url: string; token: string | null; signal: AbortSignal | null | undefined }[] = [];
  let cancelled = false;
  const previous = globalThis.fetch;
  globalThis.fetch = async (input, init) => {
    const signal = init?.signal;
    requests.push({ url: String(input), token: new Headers(init?.headers).get("X-Yuanjian-Token"), signal });
    if (options.status !== undefined) {
      return new Response(null, { status: options.status });
    }
    return new Response(
      new ReadableStream<Uint8Array>({
        start(stream) {
          if (signal) {
            signal.addEventListener("abort", () => stream.error(signal.reason));
          }
        },
        pull(stream) {
          const chunk = chunks.shift();
          if (chunk === undefined) {
            if (options.end !== false) {
              stream.close();
            }
            return new Promise<void>(() => undefined);
          }
          stream.enqueue(typeof chunk === "string" ? encoder.encode(chunk) : chunk);
        },
        cancel() {
          cancelled = true;
        },
      }),
    );
  };
  t.after(() => {
    globalThis.fetch = previous;
  });
  return { requests, isCancelled: () => cancelled };
}

test("拆在多个数据块里的帧会被拼回完整事件，没有数据的帧被忽略", async (t) => {
  const server = serveEvents(t, [
    ": keep-alive\n\n",
    encoder.encode('id: 2\nevent: task_event\ndata: {"task_id":"t1","seq":2,"kind":"text_delta","payload":"'),
    encoder.encode("你").subarray(0, 1), // 一个汉字被拆在两个数据块里
    encoder.encode("你").subarray(1),
    encoder.encode('"}\n\ndata: {"task_id":"t1","seq":3,"kind":"finished","payload":"end_turn"}\n\n'),
  ]);
  const controller = new AbortController();
  const events: TaskEvent[] = [];

  await streamTaskEvents("", "secret-token", "t 1", 1, controller.signal, (event) => {
    events.push(event);
  });

  assert.deepEqual(events, [
    { task_id: "t1", seq: 2, kind: "text_delta", payload: "你" },
    { task_id: "t1", seq: 3, kind: "finished", payload: "end_turn" },
  ]);
  assert.deepEqual(server.requests, [{ url: "/api/events?task_id=t%201&after_seq=1", token: "secret-token", signal: controller.signal }]);
});

test("连接失败时带着状态码报错", async (t) => {
  serveEvents(t, [], { status: 503 });
  await assert.rejects(
    streamTaskEvents("", "token", "t1", 0, new AbortController().signal, () => undefined),
    /HTTP 503/,
  );
});

test("坏帧让订阅报错，并取消底层连接", async (t) => {
  const server = serveEvents(t, ['data: {"task_id":"t1","seq":"2","kind":"k","payload":"p"}\n\n'], { end: false });
  await assert.rejects(
    streamTaskEvents("", "token", "t1", 0, new AbortController().signal, () => undefined),
    /事件帧字段类型不正确/,
  );
  assert.equal(server.isCancelled(), true);
});

test("取消信号会中断正在读取的事件流", { timeout: 5000 }, async (t) => {
  const controller = new AbortController();
  serveEvents(t, ['data: {"task_id":"t1","seq":2,"kind":"text_delta","payload":"你"}\n\n'], { end: false });
  const events: TaskEvent[] = [];
  let markDelivered: () => void = () => undefined;
  const delivered = new Promise<void>((resolve) => {
    markDelivered = resolve;
  });

  const pending = streamTaskEvents("", "token", "t1", 0, controller.signal, (event) => {
    events.push(event);
    markDelivered();
  });
  await delivered;
  controller.abort();

  await assert.rejects(pending, (error: unknown) => error === controller.signal.reason);
  assert.deepEqual(events, [{ task_id: "t1", seq: 2, kind: "text_delta", payload: "你" }]);
});

test("streamExecutionLogs 解析 log_chunk 与 log_done 帧", async (t) => {
  const server = serveEvents(t, [
    'id: 1\nevent: log_chunk\ndata: {"execution_id":"e 1","seq":1,"stream":"stdout","data":"U1RSRUFNXzEK"}\n\n',
    'event: log_done\ndata: {"execution_id":"e 1","status":"passed"}\n\n',
  ]);
  const chunks: ExecutionLogChunk[] = [];
  let doneStatus = "";
  const controller = new AbortController();
  await streamExecutionLogs(
    "",
    "tok",
    "e 1",
    0,
    controller.signal,
    (chunk) => chunks.push(chunk),
    (status) => {
      doneStatus = status;
    },
  );
  assert.deepEqual(chunks, [{ execution_id: "e 1", seq: 1, stream: "stdout", data: new TextEncoder().encode("STREAM_1\n") }]);
  assert.equal(doneStatus, "passed");
  assert.deepEqual(server.requests, [
    { url: "/api/executions/stream?execution_id=e%201&after_seq=0", token: "tok", signal: controller.signal },
  ]);
});
