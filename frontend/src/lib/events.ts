/** 任务事件：与 Go 端 SSE 数据帧一一对应。 */
export interface TaskEvent {
  task_id: string;
  seq: number;
  kind: string;
  payload: string;
}

/** 容器实时日志分片：与 Go 端 /api/executions/stream 的 log_chunk 一一对应。 */
export interface ExecutionLogChunk {
  execution_id: string;
  seq: number;
  stream: string;
  data: Uint8Array;
}

interface SSEFrame {
  event: string;
  data: string;
}

async function readSSEFrames(
  url: string,
  token: string,
  signal: AbortSignal,
  onFrame: (frame: SSEFrame) => void,
): Promise<void> {
  const response = await fetch(url, {
    headers: { "X-Yuanjian-Token": token, Accept: "text/event-stream" },
    signal,
  });
  if (!response.ok || !response.body) {
    throw new Error("事件流连接失败（HTTP " + response.status + "）");
  }
  const reader = response.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) {
        return;
      }
      buffer += decoder.decode(value, { stream: true });
      for (let end = buffer.indexOf("\n\n"); end >= 0; end = buffer.indexOf("\n\n")) {
        const rawFrame = buffer.slice(0, end);
        buffer = buffer.slice(end + 2);
        let event = "";
        const dataLines: string[] = [];
        for (const line of rawFrame.split("\n")) {
          if (line.startsWith("event:")) {
            event = line.slice(6).trim();
          } else if (line.startsWith("data:")) {
            dataLines.push(line.slice(5).trim());
          }
        }
        const data = dataLines.join("");
        if (data !== "") {
          onFrame({ event, data });
        }
      }
    }
  } finally {
    await reader.cancel().catch(() => undefined);
    reader.releaseLock();
  }
}

/**
 * 订阅一个任务的事件流，直到服务端在任务进入终态后关闭连接。
 * afterSeq 之前的序号不会重放，因此刷新页面后可以接着上次的进度继续读，不会重复计费。
 */
export async function streamTaskEvents(
  baseURL: string,
  token: string,
  taskID: string,
  afterSeq: number,
  signal: AbortSignal,
  onEvent: (event: TaskEvent) => void,
): Promise<void> {
  const url = baseURL + "/api/events?task_id=" + encodeURIComponent(taskID) + "&after_seq=" + afterSeq;
  await readSSEFrames(url, token, signal, ({ data }) => {
    onEvent(parseTaskEvent(data));
  });
}

/** 订阅运行中容器执行的实时 stdout/stderr ANSI 输出流。 */
export async function streamExecutionLogs(
  baseURL: string,
  token: string,
  executionID: string,
  afterSeq: number,
  signal: AbortSignal,
  onChunk: (chunk: ExecutionLogChunk) => void,
  onDone: (status: string) => void,
): Promise<void> {
  const url =
    baseURL + "/api/executions/stream?execution_id=" + encodeURIComponent(executionID) + "&after_seq=" + afterSeq;
  await readSSEFrames(url, token, signal, ({ event, data }) => {
    if (event === "log_chunk") {
      onChunk(parseLogChunk(data));
    } else if (event === "log_done") {
      const value: unknown = JSON.parse(data);
      const status =
        typeof value === "object" && value !== null && "status" in value && typeof value.status === "string"
          ? value.status
          : "unknown";
      onDone(status);
    }
  });
}

/** parseTaskEvent 校验来自 Go 端的一帧数据；字段缺失或不合法时抛错，不把坏数据交给界面。 */
function parseTaskEvent(raw: string): TaskEvent {
  const value: unknown = JSON.parse(raw);
  if (typeof value !== "object" || value === null) {
    throw new Error("事件帧不是对象");
  }
  if (!("task_id" in value) || !("seq" in value) || !("kind" in value) || !("payload" in value)) {
    throw new Error("事件帧缺少字段");
  }
  const { task_id: taskID, seq, kind, payload } = value;
  if (typeof taskID !== "string" || typeof seq !== "number" || typeof kind !== "string" || typeof payload !== "string") {
    throw new Error("事件帧字段类型不正确");
  }
  return { task_id: taskID, seq, kind, payload };
}

function parseLogChunk(raw: string): ExecutionLogChunk {
  const value: unknown = JSON.parse(raw);
  if (typeof value !== "object" || value === null) {
    throw new Error("日志帧不是对象");
  }
  if (!("execution_id" in value) || !("seq" in value) || !("stream" in value) || !("data" in value)) {
    throw new Error("日志帧缺少字段");
  }
  const { execution_id: executionID, seq, stream, data } = value;
  if (typeof executionID !== "string" || typeof seq !== "number" || typeof stream !== "string" || typeof data !== "string") {
    throw new Error("日志帧字段类型不正确");
  }
  return { execution_id: executionID, seq, stream, data: Uint8Array.from(atob(data), (ch) => ch.charCodeAt(0)) };
}
