import { memo } from "react";
import type { ComponentType, ReactNode } from "react";
import { AlertTriangle, Ban, CircleCheck, CircleSlash, FileSearch, FolderSearch, Loader2, ScanSearch } from "lucide-react";

import type { ChatTurn } from "../../bindings/yuanjian/internal/app";
import { failureLabel, finishLabel, toolReasonLabel } from "../lib/errors";
import { formatBytes } from "../lib/format";
import { readTurn } from "../lib/turns";
import type { ToolTrace, TurnView } from "../lib/turns";
import { Markdown } from "./Markdown";
import { Pill, Spinner, join } from "./ui";

/** toolIcons 是阅档记录里每种工具的小图标。 */
const toolIcons: Record<string, ComponentType<{ className?: string }>> = { read_file: FileSearch, list_dir: FolderSearch };

/** Prompt 把提问里的 @ 引用标成等宽的小标签，其余文字原样显示。 */
function Prompt({ text }: { text: string }) {
  return (
    <p className="text-sm leading-6 break-words whitespace-pre-wrap">
      {text.split(/(@[^\s@]+)/g).map((part, index) =>
        part.startsWith("@") ? (
          <code key={index} className="rounded-md bg-hover px-1.5 py-0.5 font-mono text-[13px] text-sky-300">
            {part}
          </code>
        ) : (
          part
        ),
      )}
    </p>
  );
}

function traceTarget(trace: ToolTrace): string {
  if (trace.path === "") {
    return "";
  }
  if (trace.startLine > 0) {
    return `${trace.path}:${trace.startLine}${trace.endLine >= trace.startLine ? `-${trace.endLine}` : ""}`;
  }
  return trace.path;
}

/** traceStatus 是一条阅档记录右侧的结果：读取中、已读多少、未返回结果，或被拒绝的原因。 */
function traceStatus(trace: ToolTrace): ReactNode {
  if (trace.status === "running") {
    return (
      <>
        <Spinner />
        读取中…
      </>
    );
  }
  if (trace.status === "unreturned") {
    return (
      <>
        <CircleSlash className="size-3.5" aria-hidden="true" />
        未返回结果
      </>
    );
  }
  if (trace.status === "ok") {
    return (
      <>
        <CircleCheck className="size-3.5 text-jade-400" aria-hidden="true" />
        已读 {formatBytes(trace.bytes)}
        {trace.truncated ? " · 已截断" : ""}
      </>
    );
  }
  return (
    <>
      <Ban className="size-3.5 text-brass-300" aria-hidden="true" />
      <span className="text-brass-300">已拒绝：{toolReasonLabel(trace.reason)}</span>
    </>
  );
}

interface LedgerProps {
  tools: ToolTrace[];
  onOpen: (path: string, line: number) => void;
}

/** Ledger 是“阅档记录”：这一轮回答里模型读过什么、读了多少、哪一次被拒，一行一条摊开给用户看。
 * 点一行可以在右侧预览它读的那个文件。 */
function Ledger({ tools, onOpen }: LedgerProps) {
  const denied = tools.filter((trace) => trace.status === "denied").length;
  return (
    <section aria-label="阅档记录" className="rounded-lg">
      <div className="flex h-6 items-center gap-2 px-1.5 text-xs text-fg-faint">
        <ScanSearch className="size-3.5" aria-hidden="true" />
        <span>阅档记录</span>
        <span className="font-mono">
          {tools.length} 次读取
          {denied > 0 ? ` · ${denied} 次被拒绝` : ""}
        </span>
      </div>
      <ul>
        {tools.map((trace, index) => {
          const Icon = toolIcons[trace.tool] ?? FileSearch;
          return (
            <li key={trace.callId || `${trace.tool}-${index}`}>
              <button
                type="button"
                onClick={() => onOpen(trace.path, trace.startLine)}
                disabled={trace.path === ""}
                title={trace.path === "" ? undefined : "在右侧预览 " + trace.path}
                className="flex h-6 w-full items-center gap-2 rounded-md px-1.5 text-left text-[13px] transition-colors duration-100 hover:bg-hover disabled:cursor-default motion-reduce:transition-none"
              >
                <Icon className="size-4 shrink-0 text-fg-subtle" aria-hidden="true" />
                <span className="shrink-0 text-fg-subtle">{trace.tool}</span>
                <span className="min-w-0 truncate font-mono text-xs text-fg">{traceTarget(trace)}</span>
                <span className="ml-auto flex shrink-0 items-center gap-1 text-xs text-fg-faint">{traceStatus(trace)}</span>
              </button>
            </li>
          );
        })}
      </ul>
    </section>
  );
}

type StatusTone = "run" | "ok" | "warn" | "off" | "bad";

const statusTone: Record<StatusTone, string> = {
  run: "border-transparent bg-transparent px-0 text-fg-subtle",
  ok: "border-transparent bg-transparent px-0 text-jade-300",
  warn: "border-brass-400/30 bg-brass-400/10 text-brass-300",
  off: "border-transparent bg-transparent px-0 text-fg-subtle",
  bad: "border-cinnabar-500/40 bg-cinnabar-500/10 text-cinnabar-300",
};

const statusIcon: Record<StatusTone, ComponentType<{ className?: string }>> = {
  run: Loader2,
  ok: CircleCheck,
  warn: AlertTriangle,
  off: CircleSlash,
  bad: AlertTriangle,
};

function turnStatus(view: TurnView): { tone: StatusTone; text: string } {
  if (view.tone === "run") {
    return { tone: "run", text: "正在回答…" };
  }
  if (view.tone === "bad") {
    const code = view.failureCode;
    return { tone: "bad", text: code === null || code === "" ? "失败" : "失败：" + failureLabel(code) };
  }
  if (view.tone === "ok") {
    return { tone: "ok", text: "已完成" };
  }
  if (view.finishReason === "cancelled" || view.finishReason === "interrupted") {
    return { tone: "off", text: finishLabel(view.finishReason) };
  }
  return { tone: "warn", text: "回答未完成：" + finishLabel(view.finishReason ?? "") };
}

function TurnStatus({ view }: { view: TurnView }) {
  const status = turnStatus(view);
  const Icon = statusIcon[status.tone];
  return (
    <div className="flex flex-wrap gap-2">
      <Pill key={status.tone} className={join("animate-enter motion-reduce:animate-none", statusTone[status.tone])}>
        <Icon className={join("size-3.5 shrink-0", status.tone === "run" && "animate-spin motion-reduce:animate-none")} aria-hidden="true" />
        {status.text}
      </Pill>
    </div>
  );
}

interface TurnProps {
  turn: ChatTurn;
  onOpenFile: (path: string, line: number) => void;
}

/** TurnArticle 是一轮问答：提问是靠右的气泡，工具记录一行一条，回答按 Markdown 渲染。
 * 按轮次记忆：流式回答期间只有正在变化的那一轮会重新折叠事件，历史轮次不重算。 */
export const TurnArticle = memo(function TurnArticle({ turn, onOpenFile }: TurnProps) {
  const view = readTurn(turn);
  return (
    <article className="flex animate-enter flex-col gap-3 motion-reduce:animate-none">
      {view.prompt !== "" && (
        <div className="max-w-[82%] self-end rounded-2xl bg-bubble px-4 py-2.5">
          <Prompt text={view.prompt} />
        </div>
      )}
      {view.tools.length > 0 && <Ledger tools={view.tools} onOpen={onOpenFile} />}
      {view.answer !== "" && (
        <div className={join("min-w-0", view.tone === "run" && "streaming-caret")}>
          <Markdown text={view.answer} />
        </div>
      )}
      <TurnStatus view={view} />
    </article>
  );
});
