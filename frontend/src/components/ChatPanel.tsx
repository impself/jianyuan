import { useEffect, useMemo, useRef, useState } from "react";
import type { ChangeEvent, ComponentType, KeyboardEvent } from "react";
import { ArrowUp, ChevronDown, Code2, FileCode, Plus, ShieldAlert, ShieldCheck, Square, X } from "lucide-react";

import { mentionQuery } from "../lib/mention";
import type { Mention } from "../lib/mention";
import { useLayoutStore } from "../stores/useLayoutStore";
import { isModelUsable, useWorkspaceStore } from "../stores/useWorkspaceStore";
import type { Mode } from "../stores/useWorkspaceStore";
import { TurnArticle } from "./TurnArticle";
import { Banner, Button, Chip, EmptyState, join } from "./ui";

/** maxMentionCandidates 是 @ 选择器一次列出的候选上限。 */
const maxMentionCandidates = 8;

interface ModeCopy {
  title: string;
  description: string;
  /** modeLabel 是输入框里标明当前会话性质的小标签。 */
  modeLabel: string;
  placeholder: string;
  empty: string;
  suggestions: readonly string[];
}

/** modeCopy 是两个模式各自的文案：同一套对话界面，各自的入口说明不同。 */
const modeCopy: Record<Mode, ModeCopy> = {
  coding: {
    title: "编码工作台",
    description: "只读对话：模型只能读取当前锁定版本里的文件，不会修改项目。",
    modeLabel: "只读对话",
    placeholder: "描述你的问题，@ 可以引用文件",
    empty: "还没有提问。源鉴按锁定的文件版本回答，并把每一次读取列给你看。",
    suggestions: ["概览这个项目的目录结构", "这个项目用了哪些主要依赖？", "最值得补充测试的模块是哪些？"],
  },
  audit: {
    title: "审计工作台",
    description: "独立审计会话：与编码会话互不共享历史与草稿。",
    modeLabel: "审计对话",
    placeholder: "提出审计问题，@ 可以引用文件",
    empty: "还没有提问。审计会话与编码会话完全独立，六阶段流水线在阶段 4 接入。",
    suggestions: ["这个项目处理外部输入的位置有哪些？", "梳理身份认证与权限校验的实现"],
  },
};

const modeIcon: Record<Mode, ComponentType<{ className?: string }>> = { coding: Code2, audit: ShieldAlert };
const modeColor: Record<Mode, string> = { coding: "text-jade-400", audit: "text-cinnabar-400" };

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
  const openFile = useLayoutStore((store) => store.openFile);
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

  // @ 选择器只认用户亲手敲出来的引用。草稿在输入之外被改动（发送、点击示例问题）之后，光标已经不在原来的位置上，
  // 之前识别出的引用对不上号了：收起选择器。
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

  // 输入框左下角的“引用文件”按钮：在光标处插入一个 @ 并打开选择器，和手敲 @ 的效果一样。
  const promptReference = (): void => {
    const caret = textarea.current?.selectionStart ?? state.draft.length;
    const next = state.draft.slice(0, caret) + "@" + state.draft.slice(caret);
    typedDraft.current = next; // 这是我们自己改的草稿，不要让上面那段逻辑把选择器收起来
    setDraft(mode, next);
    setMention({ start: caret, query: "" });
    setHighlight(0);
    textarea.current?.focus();
    requestAnimationFrame(() => textarea.current?.setSelectionRange(caret + 1, caret + 1));
  };

  // 点引用标签上的叉：只拿掉这一个 @ 引用；它前后各有一个空格时并成一个，别处的文字原样不动。
  const dropReference = (path: string): void => {
    const token = "@" + path;
    const at = state.draft.indexOf(token);
    if (at === -1) {
      return;
    }
    const before = state.draft.slice(0, at);
    const after = state.draft.slice(at + token.length);
    setDraft(mode, before + (before.endsWith(" ") && after.startsWith(" ") ? after.slice(1) : after));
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
  const ModeGlyph = mode === "coding" ? ShieldCheck : ShieldAlert;

  return (
    <section className="flex h-full min-w-0 flex-col" aria-label={copy.title}>
      <div ref={log} role="log" aria-live="polite" aria-label="对话记录" onScroll={onScroll} className="min-h-0 flex-1 overflow-y-auto">
        <div className="mx-auto flex w-full max-w-[748px] flex-col gap-4 px-4 py-4">
          {state.turns.length === 0 ? (
            <EmptyState
              icon={Icon}
              title={copy.title}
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
            state.turns.map((turn) => <TurnArticle key={turn.task_id} turn={turn} onOpenFile={openFile} />)
          )}
        </div>
      </div>

      <div className="shrink-0 px-4 pb-3">
        <div className="mx-auto flex w-full max-w-[748px] flex-col gap-2">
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

          <div className="relative rounded-xl border border-line bg-card shadow-[0_12px_32px_-16px_rgba(0,0,0,0.8)] transition-colors duration-150 focus-within:border-hover motion-reduce:transition-none">
            {mention !== null && candidates.length > 0 && (
              <div role="listbox" aria-label="可引用的文件" className="absolute inset-x-2 bottom-full z-10 mb-1 max-h-60 overflow-y-auto rounded-lg border border-line bg-card py-1 shadow-[0_12px_32px_-12px_rgba(0,0,0,0.9)]">
                {candidates.map((path, index) => (
                  <button
                    key={path}
                    type="button"
                    role="option"
                    aria-selected={index === active}
                    onClick={() => pick(path)}
                    onMouseEnter={() => setHighlight(index)}
                    className={join(
                      "flex h-7 w-full items-center gap-2 px-2.5 text-left font-mono text-xs",
                      index === active ? "bg-hover text-fg" : "text-fg-subtle",
                    )}
                  >
                    <FileCode className="size-3.5 shrink-0 text-fg-faint" aria-hidden="true" />
                    <span className="truncate">{path}</span>
                  </button>
                ))}
              </div>
            )}
            {referenced.length > 0 && (
              <div className="flex flex-wrap gap-1.5 px-4 pt-2.5">
                {referenced.map((path) => (
                  <Chip key={path} className="h-6 gap-1.5 rounded-md text-xs">
                    <FileCode className="size-3 shrink-0" aria-hidden="true" />
                    <span className="truncate">{path}</span>
                    <button type="button" aria-label={`取消引用 ${path}`} onClick={() => dropReference(path)} className="-mr-0.5 text-fg-faint hover:text-fg">
                      <X className="size-3" aria-hidden="true" />
                    </button>
                  </Chip>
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
              className="block max-h-56 min-h-[3.25rem] w-full resize-none bg-transparent px-4 pt-3 pb-1 text-sm leading-6 outline-none placeholder:text-fg-faint [field-sizing:content] caret-fg"
            />
            <div className="flex items-center gap-1.5 px-2 pb-2">
              <Button variant="ghost" size="icon" aria-label="引用文件" title="引用文件（也可以直接输入 @）" onClick={promptReference}>
                <Plus className="size-4" aria-hidden="true" />
              </Button>
              <span className="flex h-7 items-center gap-1.5 rounded-full px-2 text-[13px] font-medium text-fg-subtle" title={copy.description}>
                <ModeGlyph className={join("size-3.5", modeColor[mode])} aria-hidden="true" />
                {copy.modeLabel}
              </span>
              <span className="flex-1" />
              <button
                type="button"
                onClick={() => setNav("settings")}
                title="模型设置"
                className="flex h-7 max-w-48 items-center gap-1.5 rounded-full px-2 text-[13px] font-medium text-fg-subtle transition-colors duration-150 hover:bg-hover hover:text-fg motion-reduce:transition-none"
              >
                <span className="truncate">{modelConfig.Model.trim() === "" ? "未配置模型" : modelConfig.Model}</span>
                <ChevronDown className="size-3 shrink-0 text-fg-faint" aria-hidden="true" />
              </button>
              {running ? (
                <Button variant="primary" size="icon" className="rounded-md" aria-label="停止" title="停止回答" onClick={() => void cancel(mode)}>
                  <Square className="size-3 fill-current" aria-hidden="true" />
                </Button>
              ) : (
                <Button
                  variant="primary"
                  size="icon"
                  className="rounded-md"
                  aria-label="发送"
                  title="发送（Enter）"
                  disabled={state.sending || state.draft.trim() === ""}
                  onClick={() => void send(mode)}
                >
                  <ArrowUp className="size-4" aria-hidden="true" />
                </Button>
              )}
            </div>
          </div>
        </div>
      </div>
    </section>
  );
}
