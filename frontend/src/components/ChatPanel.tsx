import { memo, useEffect, useMemo, useRef, useState } from "react";
import type { ChangeEvent, ComponentType, KeyboardEvent } from "react";
import {
  AlertTriangle,
  Ban,
  CircleCheck,
  CircleSlash,
  Code2,
  FileCode,
  FileSearch,
  FolderSearch,
  Loader2,
  ScanSearch,
  Send,
  ShieldAlert,
  Square,
} from "lucide-react";

import type { ChatTurn } from "../../bindings/yuanjian/internal/app";
import { failureLabel, finishLabel, toolReasonLabel } from "../lib/errors";
import { mentionQuery } from "../lib/mention";
import type { Mention } from "../lib/mention";
import { readTurn } from "../lib/turns";
import type { ToolTrace, TurnView } from "../lib/turns";
import { isModelUsable, useWorkspaceStore } from "../stores/useWorkspaceStore";
import type { Mode } from "../stores/useWorkspaceStore";
import { Banner, Button, Chip, EmptyState, Spinner, join } from "./ui";

/** maxMentionCandidates 是 @ 选择器一次列出的候选上限。 */
const maxMentionCandidates = 8;

interface ModeCopy {
  title: string;
  description: string;
  placeholder: string;
  empty: string;
  suggestions: readonly string[];
}

/** modeCopy 是两个模式各自的文案：同一套对话界面，各自的入口说明不同。 */
const modeCopy: Record<Mode, ModeCopy> = {
  coding: {
    title: "编码工作台",
    description: "只读对话：模型只能读取当前锁定版本里的文件，不会修改项目。",
    placeholder: "描述你的问题，@ 可以引用文件",
    empty: "还没有提问。源鉴按锁定的文件版本回答，并把每一次读取列给你看。",
    suggestions: ["概览这个项目的目录结构", "这个项目用了哪些主要依赖？", "最值得补充测试的模块是哪些？"],
  },
  audit: {
    title: "审计工作台",
    description: "独立审计会话：与编码会话互不共享历史与草稿。",
    placeholder: "提出审计问题，@ 可以引用文件",
    empty: "还没有提问。审计会话与编码会话完全独立，六阶段流水线在阶段 4 接入。",
    suggestions: ["这个项目处理外部输入的位置有哪些？", "梳理身份认证与权限校验的实现"],
  },
};

const modeIcon: Record<Mode, ComponentType<{ className?: string }>> = { coding: Code2, audit: ShieldAlert };
const toolIcons: Record<string, ComponentType<{ className?: string }>> = { read_file: FileSearch, list_dir: FolderSearch };

function formatBytes(bytes: number): string {
  return bytes < 1024 ? `${bytes} B` : `${(bytes / 1024).toFixed(1)} KB`;
}

/** Prompt 把提问里的 @ 引用标成等宽并染上模式色，其余文字原样显示。 */
function Prompt({ text }: { text: string }) {
  return (
    <p className="text-sm leading-6 break-words whitespace-pre-wrap">
      {text.split(/(@[^\s@]+)/g).map((part, index) =>
        part.startsWith("@") ? (
          <code key={index} className="rounded-sm bg-ink-800 px-1 font-mono text-xs text-(--accent)">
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

function LedgerRow({ trace }: { trace: ToolTrace }) {
  const Icon = toolIcons[trace.tool] ?? FileSearch;
  return (
    <li className="flex items-center gap-2 border-b border-ink-800 px-3 py-1.5 font-mono text-xs last:border-b-0">
      <Icon className="size-3.5 shrink-0 text-paper-500" aria-hidden="true" />
      <span className="shrink-0 text-paper-300">{trace.tool}</span>
      <span className="min-w-0 truncate text-paper-50">{traceTarget(trace)}</span>
      <span className="ml-auto flex shrink-0 items-center gap-1 font-mono text-[11px]">
        {trace.status === "running" ? (
          <>
            <Spinner />
            <span className="font-sans text-paper-500">读取中…</span>
          </>
        ) : trace.status === "unreturned" ? (
          <>
            <CircleSlash className="size-3.5 text-paper-500" aria-hidden="true" />
            <span className="font-sans text-paper-500">未返回结果</span>
          </>
        ) : trace.status === "ok" ? (
          <>
            <CircleCheck className="size-3.5 text-jade-400" aria-hidden="true" />
            <span className="font-sans text-paper-300">
              已读 {formatBytes(trace.bytes)}
              {trace.truncated ? " · 已截断" : ""}
            </span>
          </>
        ) : (
          <>
            <Ban className="size-3.5 text-brass-300" aria-hidden="true" />
            <span className="font-sans text-brass-300">已拒绝：{toolReasonLabel(trace.reason)}</span>
          </>
        )}
      </span>
    </li>
  );
}

/** Ledger 是“阅档记录”：这一轮回答里模型读过什么、读了多少、哪一次被拒，全部摊开给用户看。 */
function Ledger({ tools }: { tools: ToolTrace[] }) {
  const denied = tools.filter((trace) => trace.status === "denied").length;
  return (
    <section aria-label="阅档记录" className="overflow-hidden rounded-md border border-ink-800 bg-ink-900">
      <header className="flex items-center gap-2 border-b border-ink-800 px-3 py-1.5 text-[11px] text-paper-500">
        <ScanSearch className="size-3.5" aria-hidden="true" />
        <span className="font-medium tracking-wide">阅档记录</span>
        <span className="font-mono">
          {tools.length} 次读取
          {denied > 0 ? ` · ${denied} 次被拒绝` : ""}
        </span>
      </header>
      <ul>
        {tools.map((trace, index) => (
          <LedgerRow key={trace.callId || `${trace.tool}-${index}`} trace={trace} />
        ))}
      </ul>
    </section>
  );
}

type StatusTone = "run" | "ok" | "warn" | "off" | "bad";

const statusTone: Record<StatusTone, { icon: ComponentType<{ className?: string }>; className: string; iconClassName: string }> = {
  run: { icon: Loader2, className: "text-(--accent)", iconClassName: "animate-spin motion-reduce:animate-none" },
  ok: { icon: CircleCheck, className: "text-jade-400", iconClassName: "" },
  warn: { icon: AlertTriangle, className: "text-brass-300", iconClassName: "" },
  off: { icon: CircleSlash, className: "text-paper-500", iconClassName: "" },
  bad: { icon: AlertTriangle, className: "text-cinnabar-400", iconClassName: "" },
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
  const { icon: Icon, className, iconClassName } = statusTone[status.tone];
  return (
    <p className={join("flex items-center gap-1.5 text-xs", className)}>
      <Icon className={join("size-3.5 shrink-0", iconClassName)} aria-hidden="true" />
      {status.text}
    </p>
  );
}

/** TurnArticle 是一轮问答。按轮次记忆：流式回答期间只有正在变化的那一轮会重新折叠事件，历史轮次不重算。 */
const TurnArticle = memo(function TurnArticle({ turn }: { turn: ChatTurn }) {
  const view = readTurn(turn);
  return (
    <article className="flex flex-col gap-3">
      {view.prompt !== "" && (
        <div className="border-l-2 border-(--accent) bg-ink-900 px-3 py-2">
          <Prompt text={view.prompt} />
        </div>
      )}
      {view.tools.length > 0 && <Ledger tools={view.tools} />}
      {view.answer !== "" && (
        <div className="text-sm leading-7 break-words whitespace-pre-wrap">
          {view.answer}
          {view.tone === "run" && (
            <span
              className="ml-0.5 inline-block h-[1.05em] w-0.5 translate-y-[3px] bg-(--accent) motion-safe:animate-pulse"
              aria-hidden="true"
            />
          )}
        </div>
      )}
      <TurnStatus view={view} />
    </article>
  );
});

interface Props {
  mode: Mode;
}

/** ChatPanel 是编码与审计共用的流式对话区；两个模式各自传入自己的 mode，状态互不相干。 */
export function ChatPanel({ mode }: Props) {
  const state = useWorkspaceStore((store) => store.modes[mode]);
  const files = useWorkspaceStore((store) => store.files);
  const providers = useWorkspaceStore((store) => store.providers);
  const modelConfig = useWorkspaceStore((store) => store.modelConfig);
  const send = useWorkspaceStore((store) => store.send);
  const cancel = useWorkspaceStore((store) => store.cancel);
  const setDraft = useWorkspaceStore((store) => store.setDraft);
  const insertMention = useWorkspaceStore((store) => store.insertMention);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const [mention, setMention] = useState<Mention | null>(null);
  const [highlight, setHighlight] = useState(0);
  const textarea = useRef<HTMLTextAreaElement>(null);
  const log = useRef<HTMLDivElement>(null);
  const stickToBottom = useRef(true);
  const copy = modeCopy[mode];
  const Icon = modeIcon[mode];

  // 用户往回翻历史时不跟着新内容滚动；只有停在底部附近才继续跟随。
  useEffect(() => {
    const node = log.current;
    if (node !== null && stickToBottom.current) {
      node.scrollTop = node.scrollHeight;
    }
  }, [state.turns]);

  // @ 选择器只认用户亲手敲出来的引用。草稿在输入之外被改动（发送、点击文件树、点示例问题）之后，
  // 光标已经不在原来的位置上，之前识别出的引用对不上号了：收起选择器。
  const typedDraft = useRef(state.draft);
  useEffect(() => {
    if (state.draft !== typedDraft.current) {
      typedDraft.current = state.draft;
      setMention(null);
    }
  }, [state.draft]);

  const onScroll = (): void => {
    const node = log.current;
    if (node !== null) {
      stickToBottom.current = node.scrollHeight - node.scrollTop - node.clientHeight < 48;
    }
  };

  const candidates = useMemo(() => {
    if (mention === null) {
      return [];
    }
    const query = mention.query.toLowerCase();
    return files.filter((path) => path.toLowerCase().includes(query)).slice(0, maxMentionCandidates);
  }, [files, mention]);
  const active = Math.min(highlight, Math.max(candidates.length - 1, 0));

  const fileSet = useMemo(() => new Set(files), [files]);
  const referenced = useMemo(() => {
    const found = new Set<string>();
    for (const match of state.draft.matchAll(/@([^\s@]+)/g)) {
      const path = match[1];
      if (path !== undefined && fileSet.has(path)) {
        found.add(path);
      }
    }
    return [...found];
  }, [fileSet, state.draft]);

  const pick = (path: string): void => {
    const caret = textarea.current?.selectionStart ?? state.draft.length;
    insertMention(mode, mention?.start ?? caret, caret, path);
    setMention(null);
    textarea.current?.focus();
  };

  const onChange = (event: ChangeEvent<HTMLTextAreaElement>): void => {
    const { value, selectionStart } = event.target;
    typedDraft.current = value;
    setDraft(mode, value);
    setMention(mentionQuery(value, selectionStart));
    setHighlight(0);
  };

  const onKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>): void => {
    if (event.nativeEvent.isComposing) {
      return; // 中文输入法选字时的回车不是发送
    }
    if (mention !== null && candidates.length > 0) {
      if (event.key === "ArrowDown") {
        event.preventDefault();
        setHighlight((current) => (current + 1) % candidates.length);
        return;
      }
      if (event.key === "ArrowUp") {
        event.preventDefault();
        setHighlight((current) => (current - 1 + candidates.length) % candidates.length);
        return;
      }
      if (event.key === "Enter" || event.key === "Tab") {
        event.preventDefault();
        const path = candidates[active];
        if (path !== undefined) {
          pick(path);
        }
        return;
      }
      if (event.key === "Escape") {
        event.preventDefault();
        setMention(null);
        return;
      }
    }
    if (event.key === "Enter" && !event.shiftKey) {
      event.preventDefault();
      void send(mode);
    }
  };

  const running = state.activeTaskID !== null;

  return (
    <section className="flex h-full min-w-0 flex-col" aria-label={copy.title}>
      <header className="flex h-11 shrink-0 items-center gap-2 border-b border-ink-800 bg-ink-900 px-4">
        <Icon className="size-4 shrink-0 text-(--accent)" aria-hidden="true" />
        <h1 className="shrink-0 text-[13px] font-semibold">{copy.title}</h1>
        <span className="h-3 w-px shrink-0 bg-ink-700" aria-hidden="true" />
        <p className="truncate text-xs text-paper-500">{copy.description}</p>
      </header>

      <div ref={log} role="log" aria-live="polite" aria-label="对话记录" onScroll={onScroll} className="min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto flex w-full max-w-[46rem] flex-col gap-8 px-6 py-6">
          {state.turns.length === 0 ? (
            <EmptyState
              icon={Icon}
              title="还没有提问"
              action={
                <div className="mt-1 flex flex-wrap justify-center gap-2">
                  {copy.suggestions.map((text) => (
                    <Button key={text} size="small" onClick={() => setDraft(mode, text)}>
                      {text}
                    </Button>
                  ))}
                </div>
              }
            >
              {copy.empty}
            </EmptyState>
          ) : (
            state.turns.map((turn) => <TurnArticle key={turn.task_id} turn={turn} />)
          )}
        </div>
      </div>

      <div className="shrink-0 border-t border-ink-800 bg-ink-900 px-6 py-3">
        <div className="mx-auto flex w-full max-w-[46rem] flex-col gap-2">
          {state.notice !== null && (
            <Banner
              tone="warn"
              action={
                state.notice.action !== null && (
                  <Button variant="ghost" onClick={() => setNav(state.notice?.action ?? "settings")}>
                    前往{state.notice.action === "settings" ? "设置" : "项目"}
                  </Button>
                )
              }
            >
              {state.notice.text}
            </Banner>
          )}
          {state.error !== null && <Banner tone="bad">{state.error}</Banner>}
          {!isModelUsable(modelConfig, providers) && (
            <Banner
              tone="warn"
              action={
                <Button variant="ghost" onClick={() => setNav("settings")}>
                  前往设置
                </Button>
              }
            >
              尚未配置可用的模型，配置后才能发送提问。
            </Banner>
          )}

          <div className="relative rounded-lg border border-ink-700 bg-ink-850 shadow-[0_12px_32px_-16px_rgba(0,0,0,0.8)] transition-colors duration-150 focus-within:border-(--accent) motion-reduce:transition-none">
            {mention !== null && candidates.length > 0 && (
              <div
                role="listbox"
                aria-label="可引用的文件"
                className="absolute inset-x-2 bottom-full z-10 mb-1 max-h-60 overflow-y-auto rounded-md border border-ink-700 bg-ink-850 py-1 shadow-[0_12px_32px_-12px_rgba(0,0,0,0.9)]"
              >
                {candidates.map((path, index) => (
                  <button
                    key={path}
                    type="button"
                    role="option"
                    aria-selected={index === active}
                    onClick={() => pick(path)}
                    onMouseEnter={() => setHighlight(index)}
                    className={join(
                      "flex w-full items-center gap-2 px-3 py-1.5 text-left font-mono text-xs",
                      index === active ? "bg-ink-800 text-paper-50" : "text-paper-300",
                    )}
                  >
                    <FileCode className="size-3.5 shrink-0 text-paper-500" aria-hidden="true" />
                    <span className="truncate">{path}</span>
                  </button>
                ))}
              </div>
            )}
            <textarea
              ref={textarea}
              value={state.draft}
              onChange={onChange}
              onKeyDown={onKeyDown}
              rows={2}
              aria-label="提问输入框"
              placeholder={copy.placeholder}
              spellCheck={false}
              className="block max-h-56 min-h-[3.5rem] w-full resize-none bg-transparent px-3.5 pt-3 pb-1 text-sm leading-6 outline-none placeholder:text-paper-500 [field-sizing:content] caret-(--accent)"
            />
            <div className="flex flex-wrap items-center gap-2 px-2 pb-2">
              {referenced.map((path) => (
                <Chip key={path} className="max-w-56">
                  <FileCode className="size-3 shrink-0" aria-hidden="true" />
                  <span className="truncate">{path}</span>
                </Chip>
              ))}
              <span className="flex-1" />
              {running && (
                <Button variant="ghost" onClick={() => void cancel(mode)}>
                  <Square className="size-3" />
                  停止
                </Button>
              )}
              <Button variant="primary" disabled={running || state.sending || state.draft.trim() === ""} onClick={() => void send(mode)}>
                <Send className="size-3.5" />
                发送
              </Button>
            </div>
          </div>
        </div>
      </div>
    </section>
  );
}
