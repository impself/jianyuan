import type { TaskEvent } from "./events";

/** 重连等待从 reconnectDelayMs 起每次翻倍，最长不超过 maxReconnectDelayMs。 */
const reconnectDelayMs = 1000;
const maxReconnectDelayMs = 5000;
/** 一次提问后端最多跑两分钟（含收尾）。超过这个时间还连不上就不再重试，把局面如实告诉用户。 */
const giveUpAfterMs = 4 * 60_000;

/** TaskFollower 是 followTask 需要的外部能力：怎么订阅事件流、怎么判断任务是否已经结束。 */
export interface TaskFollower {
  /** 订阅一次事件流；连接结束时可能还没有读到任务终态。 */
  open(afterSeq: number, emit: (event: TaskEvent) => void): Promise<void>;
  /** 连接中断后判断任务是否已经结束。拿不到答案时按“仍在进行”处理。 */
  isSettled(): Promise<boolean>;
  /** 取消后不再订阅，等待重连的间隙也会立刻结束。 */
  signal: AbortSignal;
  /** 重连等待与放弃期限；默认值面向真实使用，测试时调小。 */
  timing?: { retryDelayMs: number; giveUpAfterMs: number };
}

/**
 * followTask 持续读一个任务的事件流，直到任务结束。连接中断不等于任务停了：每个事件都已落库，
 * 接着上次的序号续读就不会丢，所以中断后先确认任务是否仍在进行，再用递增的间隔重连。
 * onReconnecting(true) 在第一次重连前调用，结束时一定再调用一次 onReconnecting(false)。
 */
export async function followTask(
  afterSeq: number,
  follower: TaskFollower,
  onEvent: (event: TaskEvent) => void,
  onReconnecting: (reconnecting: boolean) => void,
): Promise<void> {
  const retryDelayMs = follower.timing?.retryDelayMs ?? reconnectDelayMs;
  const giveUpAt = Date.now() + (follower.timing?.giveUpAfterMs ?? giveUpAfterMs);
  const maxDelayMs = Math.max(retryDelayMs, maxReconnectDelayMs);
  let retrying = false;
  try {
    for (let cursor = afterSeq, delay = retryDelayMs; ; delay = Math.min(delay * 2, maxDelayMs)) {
      let terminal = false;
      let failure: unknown = new Error("事件流在任务结束前关闭");
      try {
        await follower.open(cursor, (event) => {
          onEvent(event);
          cursor = Math.max(cursor, event.seq);
          terminal ||= event.kind === "finished" || event.kind === "error";
        });
      } catch (error) {
        failure = error;
      }
      if (terminal) return;
      follower.signal.throwIfAborted();
      if (await follower.isSettled().catch(() => false)) return;
      if (Date.now() >= giveUpAt) throw failure;
      if (!retrying) {
        retrying = true;
        onReconnecting(true);
      }
      await abortableDelay(delay, follower.signal);
    }
  } finally {
    if (retrying) onReconnecting(false);
  }
}

/** abortableDelay 等待 ms 毫秒；等待期间 signal 被取消时立即以 AbortError 结束，不留悬空的定时器。 */
function abortableDelay(ms: number, signal: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => {
      signal.removeEventListener("abort", abort);
      resolve();
    }, ms);
    const abort = (): void => {
      clearTimeout(timer);
      reject(new DOMException("事件流订阅已取消", "AbortError"));
    };
    if (signal.aborted) {
      abort();
    } else {
      signal.addEventListener("abort", abort, { once: true });
    }
  });
}
