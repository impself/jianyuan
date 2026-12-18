/** 任务事件：与 Go 端 SSE 数据帧一一对应。 */
export interface TaskEvent {
  task_id: string;
  seq: number;
  kind: string;
  payload: string;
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
        const frame = buffer.slice(0, end);
        buffer = buffer.slice(end + 2);
        const data = frame
          .split("\n")
          .filter((line) => line.startsWith("data:"))
          .map((line) => line.slice(5).trim())
          .join("");
        if (data !== "") {
          onEvent(parseTaskEvent(data));
        }
      }
    }
  } finally {
    await reader.cancel().catch(() => undefined);
    reader.releaseLock();
  }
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
