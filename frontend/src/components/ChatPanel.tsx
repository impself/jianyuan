import { useEffect, useMemo, useRef, useState } from "react";
import type { ChangeEvent, KeyboardEvent } from "react";
import { AnimatePresence, motion } from "framer-motion";
import {
  ArrowDown,
  ArrowUp,
  AtSign,
  ChevronDown,
  Code2,
  FileCode,
  FolderOpen,
  ShieldAlert,
  ShieldCheck,
  Slash,
  Square,
  X,
} from "lucide-react";
import { StickToBottom, useStickToBottomContext } from "use-stick-to-bottom";

import { mentionQuery } from "../lib/mention";
import type { Mention } from "../lib/mention";
import { redactPath } from "../lib/redact";
import { builtinSlashCommands, filterSlashCommands, slashQuery } from "../lib/slash";
import type { SlashCommandItem, SlashQuery } from "../lib/slash";
import { useLayoutStore } from "../stores/useLayoutStore";
import { isModelUsable, useWorkspaceStore } from "../stores/useWorkspaceStore";
import type { Mode } from "../stores/useWorkspaceStore";
import { CleanupModal } from "./CleanupModal";
import { ContextStatusBar } from "./ContextStatusBar";
import { GitDeliveryPanel } from "./GitDeliveryPanel";
import { KnowledgeTodoDrawer } from "./KnowledgeTodoDrawer";
import { SessionBar } from "./SessionBar";
import { TurnArticle } from "./TurnArticle";
import { Beam } from "../fx/Beam";
import { CoreAurora } from "../fx/CoreAurora";
import { Metal } from "../fx/Metal";
import { SpotlightCard } from "../fx/SpotlightCard";
import { ThinkingOrb } from "../fx/ThinkingOrb";
import { Banner, Button, Chip, Kbd, join } from "./ui";

const maxMentionCandidates = 8;

interface ModeCopy {
  title: string;
  description: string;
  modeLabel: string;
  placeholder: string;
  empty: string;
  templates: readonly { title: string; detail: string; prompt: string }[];
}

const modeCopy: Record<Mode, ModeCopy> = {
  coding: {
    title: "编码工作台",
    description: "只读对话：模型仅读取当前锁定版本内的允许文件，绝不直接改写本地项目。",
    modeLabel: "只读对话",
    placeholder: "问点什么，或输入 @ 引用文件、/ 快捷命令…",
    empty: "每次读取都以清晰无框时间线呈现，可一键定位到右侧源码检查器。",
    templates: [
      { title: "概览项目结构", detail: "识别目录职责与主入口", prompt: "概览这个项目的目录结构、入口点与各核心模块的职责。" },
      { title: "梳理核心依赖", detail: "汇总关键依赖与用途", prompt: "这个项目使用了哪些主要依赖？说明各自承担的角色。" },
      { title: "识别测试缺口", detail: "定位高风险未覆盖模块", prompt: "结合当前文件清单与实现，列出最值得优先补充测试的模块及原因。" },
    ],
  },
  audit: {
    title: "安全审计工作台",
    description: "独立审计会话：与编码会话互不共享历史与草稿，切换零模型开销。",
    modeLabel: "审计对话",
    placeholder: "提出审计问题，@ 引用文件、/ 审计模板…",
    empty: "Clearwing 六阶段自动化流水线已在「审计」驾驶舱就绪；也可在此直接发起独立只读审计对话。",
    templates: [
      { title: "梳理外部输入入口", detail: "HTTP / CLI / IPC 边界", prompt: "梳理这个项目所有处理外部输入的入口位置，并标注对应文件路径与行号。" },
      { title: "审查认证与权限", detail: "令牌、会话与越权校验", prompt: "审查身份认证、令牌校验与权限边界实现，列出可疑路径与依据。" },
      { title: "排查注入与逃逸", detail: "命令 / SQL / 路径拼接", prompt: "查找项目中存在命令执行、SQL 拼接或文件路径拼接的位置，说明防护是否到位。" },
    ],
  },
};

function ScrollToBottomButton() {
  const { isAtBottom, scrollToBottom } = useStickToBottomContext();
  return (
    <AnimatePresence>
      {!isAtBottom && (
        <motion.button
          key="scroll-bottom"
          type="button"
          initial={{ opacity: 0, y: 10, scale: 0.94 }}
          animate={{ opacity: 1, y: 0, scale: 1 }}
          exit={{ opacity: 0, y: 8, scale: 0.94 }}
          transition={{ duration: 0.18, ease: [0.16, 1, 0.3, 1] }}
          onClick={() => void scrollToBottom()}
          aria-label="回到底部"
          className="prism-popover absolute bottom-3 left-1/2 z-10 inline-flex h-7 -translate-x-1/2 items-center gap-1.5 rounded-full border border-line-strong px-3 text-xs text-fg hover:text-accent"
        >
          <ArrowDown className="size-3" aria-hidden="true" />
          回到底部
        </motion.button>
      )}
    </AnimatePresence>
  );
}

function EmptyWorkbench({ mode, onSelectTemplate }: { mode: Mode; onSelectTemplate: (prompt: string) => void }) {
  const project = useWorkspaceStore((store) => store.project);
  const recent = useWorkspaceStore((store) => store.recent);
  const openFolder = useWorkspaceStore((store) => store.openFolder);
  const openPath = useWorkspaceStore((store) => store.openPath);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const privacyMode = useLayoutStore((store) => store.privacyMode);
  const copy = modeCopy[mode];
  const otherMode: Mode = mode === "coding" ? "audit" : "coding";

  return (
    <div className="relative mx-auto flex w-full max-w-[780px] flex-1 flex-col justify-center gap-6 py-10">
      {/* 流动极光：随编码（冰青钴蓝）/ 审计（琥珀朱砂）实时换色 */}
      <CoreAurora className="-inset-x-8 -top-6 bottom-0 rounded-[28px]" opacity={0.4} />

      <motion.div
        initial={{ opacity: 0, y: 12 }}
        animate={{ opacity: 1, y: 0 }}
        transition={{ duration: 0.42, ease: [0.16, 1, 0.3, 1] }}
        className="relative z-10 flex flex-col items-center gap-3 text-center"
      >
        <ThinkingOrb state="breathing" size={64} label={copy.title} />
        <div className="space-y-1.5">
          <h2 className="font-display text-[26px] leading-tight font-semibold tracking-tight text-fg">{copy.title}</h2>
          <p className="max-w-md text-[13px] text-fg-subtle">{copy.empty}</p>
        </div>
        <div className="mt-1 flex flex-wrap items-center justify-center gap-2">
          <Metal variant="button" accent>
            <Button variant="primary" size="small" onClick={() => void openFolder()}>
              <FolderOpen className="size-3.5" aria-hidden="true" />
              打开本地项目
            </Button>
          </Metal>
          <Button variant="secondary" size="small" onClick={() => setNav(otherMode)}>
            {otherMode === "audit" ? (
              <ShieldAlert className="size-3.5 text-fg-subtle" aria-hidden="true" />
            ) : (
              <Code2 className="size-3.5 text-fg-subtle" aria-hidden="true" />
            )}
            切换到{otherMode === "audit" ? "安全审计" : "编码工作台"}
          </Button>
        </div>
      </motion.div>

      <section aria-label="预设任务模板" className="relative z-10 grid gap-3 sm:grid-cols-3">
        {copy.templates.map((item, idx) => (
          <motion.div
            key={item.title}
            initial={{ opacity: 0, y: 10 }}
            animate={{ opacity: 1, y: 0 }}
            transition={{ duration: 0.34, delay: 0.06 + idx * 0.05, ease: [0.16, 1, 0.3, 1] }}
          >
            <SpotlightCard className="h-full">
              <button
                type="button"
                onClick={() => onSelectTemplate(item.prompt)}
                className="flex h-full w-full flex-col items-start gap-1 p-4 text-left"
              >
                <span className="text-[13px] font-medium text-fg">{item.title}</span>
                <span className="text-xs text-fg-faint">{item.detail}</span>
                {/* 顶盖滑开：悬停时露出将要填入的完整 Prompt */}
                <span className="mt-1 max-h-0 overflow-hidden text-[11px] leading-4 text-fg-subtle transition-all duration-300 group-hover:max-h-24">
                  {item.prompt}
                </span>
                <span className="mt-auto pt-1 text-[11px] text-accent">填入输入框 →</span>
              </button>
            </SpotlightCard>
          </motion.div>
        ))}
      </section>

      {project === null && recent.length > 0 && (
        <section aria-label="最近工作区" className="space-y-2">
          <h3 className="px-1 text-[11px] font-medium tracking-wide text-fg-faint">最近工作区</h3>
          <div className="prism-surface divide-y divide-line overflow-hidden rounded-[12px] border border-line">
            {recent.slice(0, 4).map((item) => (
              <button
                key={item.ProjectID}
                type="button"
                onClick={() => void openPath(item.RootPath)}
                className="flex w-full items-center gap-2.5 px-3.5 py-2.5 text-left text-xs transition-colors hover:bg-hover"
              >
                <FolderOpen className="size-3.5 shrink-0 text-fg-ghost" aria-hidden="true" />
                <span className="font-medium text-fg">{item.Name}</span>
                <span className="ml-auto truncate font-mono text-[11px] text-fg-ghost">
                  {redactPath(item.RootPath, privacyMode)}
                </span>
              </button>
            ))}
          </div>
        </section>
      )}
    </div>
  );
}

interface Props {
  mode: Mode;
}

/** ChatPanel：居中呼吸感流式消息区 + 悬浮熏黑/冷晶光学控制台。 */
export function ChatPanel({ mode }: Props) {
  const projectID = useWorkspaceStore((store) => store.project?.ProjectID);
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
  const openToolTrace = useLayoutStore((store) => store.openToolTrace);

  const [mention, setMention] = useState<Mention | null>(null);
  const [slash, setSlash] = useState<SlashQuery | null>(null);
  const [highlight, setHighlight] = useState(0);
  const textarea = useRef<HTMLTextAreaElement>(null);
  const copy = modeCopy[mode];

  const typedDraft = useRef(state.draft);
  useEffect(() => {
    if (state.draft !== typedDraft.current) {
      typedDraft.current = state.draft;
      setMention(null);
      setSlash(null);
    }
  }, [state.draft]);

  const allSlash = useMemo(() => builtinSlashCommands(mode), [mode]);
  const slashCandidates = useMemo(
    () => (slash === null ? [] : filterSlashCommands(allSlash, slash.query)),
    [allSlash, slash],
  );
  const mentionCandidates = useMemo(() => {
    if (mention === null) return [];
    const query = mention.query.toLowerCase();
    return files.filter((path) => path.toLowerCase().includes(query)).slice(0, maxMentionCandidates);
  }, [files, mention]);

  const popupKind =
    mention !== null && mentionCandidates.length > 0
      ? "mention"
      : slash !== null && slashCandidates.length > 0
        ? "slash"
        : null;
  const popupCount = popupKind === "mention" ? mentionCandidates.length : popupKind === "slash" ? slashCandidates.length : 0;
  const active = Math.min(highlight, Math.max(popupCount - 1, 0));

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

  const pickMention = (path: string): void => {
    const caret = textarea.current?.selectionStart ?? state.draft.length;
    insertMention(mode, mention?.start ?? caret, caret, path);
    setMention(null);
    textarea.current?.focus();
  };

  const applySlash = (item: SlashCommandItem): void => {
    setSlash(null);
    if (item.kind === "action") {
      const start = slash?.start ?? 0;
      const caret = textarea.current?.selectionStart ?? state.draft.length;
      const stripped = (state.draft.slice(0, start) + state.draft.slice(caret)).trim();
      typedDraft.current = stripped;
      setDraft(mode, stripped);
      if (item.id === "switch-audit") setNav("audit");
      else if (item.id === "switch-coding") setNav("coding");
      else if (item.id === "open-settings") setNav("settings");
      return;
    }
    const next = item.template ?? "";
    typedDraft.current = next;
    setDraft(mode, next);
    textarea.current?.focus();
  };

  const insertTrigger = (char: "@" | "/"): void => {
    const caret = textarea.current?.selectionStart ?? state.draft.length;
    const next = state.draft.slice(0, caret) + char + state.draft.slice(caret);
    typedDraft.current = next;
    setDraft(mode, next);
    if (char === "@") {
      setSlash(null);
      setMention({ start: caret, query: "" });
    } else {
      setMention(null);
      setSlash({ start: caret, query: "" });
    }
    setHighlight(0);
    textarea.current?.focus();
    requestAnimationFrame(() => textarea.current?.setSelectionRange(caret + 1, caret + 1));
  };

  const dropReference = (path: string): void => {
    const token = "@" + path;
    const at = state.draft.indexOf(token);
    if (at === -1) return;
    const before = state.draft.slice(0, at);
    const after = state.draft.slice(at + token.length);
    setDraft(mode, before + (before.endsWith(" ") && after.startsWith(" ") ? after.slice(1) : after));
  };

  const onChange = (event: ChangeEvent<HTMLTextAreaElement>): void => {
    const { value, selectionStart } = event.target;
    typedDraft.current = value;
    setDraft(mode, value);
    const nextMention = mentionQuery(value, selectionStart);
    setMention(nextMention);
    setSlash(nextMention === null ? slashQuery(value, selectionStart) : null);
    setHighlight(0);
  };

  const onKeyDown = (event: KeyboardEvent<HTMLTextAreaElement>): void => {
    if (event.nativeEvent.isComposing) return;
    if (popupKind !== null && popupCount > 0) {
      if (event.key === "ArrowDown") {
        event.preventDefault();
        setHighlight((current) => (current + 1) % popupCount);
        return;
      }
      if (event.key === "ArrowUp") {
        event.preventDefault();
        setHighlight((current) => (current - 1 + popupCount) % popupCount);
        return;
      }
      if (event.key === "Enter" || event.key === "Tab") {
        event.preventDefault();
        if (popupKind === "mention") {
          const path = mentionCandidates[active];
          if (path !== undefined) pickMention(path);
        } else {
          const item = slashCandidates[active];
          if (item !== undefined) applySlash(item);
        }
        return;
      }
      if (event.key === "Escape") {
        event.preventDefault();
        setMention(null);
        setSlash(null);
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
      <SessionBar mode={mode} />
      <StickToBottom className="relative min-h-0 flex-1" resize="smooth" initial="instant">
        <StickToBottom.Content
          role="log"
          aria-live="polite"
          aria-label="对话记录"
          className="flex min-h-full flex-col px-5 pt-5 pb-4"
        >
          {state.turns.length === 0 ? (
            <EmptyWorkbench
              mode={mode}
              onSelectTemplate={(prompt) => {
                setDraft(mode, prompt);
                textarea.current?.focus();
              }}
            />
          ) : (
            <div className="mx-auto flex w-full max-w-[780px] flex-col gap-6">
              {state.turns.map((turn) => (
                <TurnArticle key={turn.task_id} turn={turn} onOpenFile={openFile} onInspectTool={openToolTrace} />
              ))}
            </div>
          )}
        </StickToBottom.Content>
        <ScrollToBottomButton />
      </StickToBottom>

      {/* 底部悬浮光学控制台（无生硬横线切割） */}
      <div className="shrink-0 px-5 pb-4 pt-1">
        <div className="mx-auto flex w-full max-w-[780px] flex-col gap-2">
          {state.notice !== null && (
            <Banner
              tone="warn"
              action={
                state.notice.action !== null && (
                  <Button variant="ghost" size="small" onClick={() => setNav(state.notice?.action ?? "settings")}>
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
                <Button variant="ghost" size="small" onClick={() => setNav("settings")}>
                  前往设置
                </Button>
              }
            >
              尚未配置可用的模型或密钥，配置后即可发送指令。
            </Banner>
          )}
          {mode === "coding" && (
            <>
              <div className="flex flex-wrap items-center gap-1">
                <KnowledgeTodoDrawer key={`knowledge-${projectID}`} />
                <CleanupModal key={`cleanup-${projectID}`} />
                <GitDeliveryPanel key={`git-${projectID}`} />
              </div>
              <ContextStatusBar mentionedPaths={referenced} />
            </>
          )}

          <Beam active={running} size="md" className="block">
          <div className="prism-console relative rounded-[18px] transition-shadow duration-200">
            <div aria-hidden="true" className="prism-rim-subtle pointer-events-none mx-5 h-px opacity-80" />

            {popupKind === "mention" && (
              <div
                role="listbox"
                aria-label="可引用的文件"
                className="prism-popover absolute inset-x-0 bottom-full z-20 mb-2 max-h-60 overflow-y-auto rounded-[12px] border border-line-strong p-1.5"
              >
                {mentionCandidates.map((path, index) => (
                  <button
                    key={path}
                    type="button"
                    role="option"
                    aria-selected={index === active}
                    onClick={() => pickMention(path)}
                    onMouseEnter={() => setHighlight(index)}
                    className={join(
                      "flex h-7 w-full items-center gap-2 rounded-[7px] px-2.5 text-left font-mono text-xs",
                      index === active ? "bg-hover text-fg" : "text-fg-subtle",
                    )}
                  >
                    <FileCode className="size-3.5 shrink-0 text-fg-ghost" aria-hidden="true" />
                    <span className="truncate">{path}</span>
                  </button>
                ))}
              </div>
            )}

            {popupKind === "slash" && (
              <div
                role="listbox"
                aria-label="快捷命令"
                className="prism-popover absolute inset-x-0 bottom-full z-20 mb-2 max-h-64 overflow-y-auto rounded-[12px] border border-line-strong p-1.5"
              >
                {slashCandidates.map((item, index) => (
                  <button
                    key={item.id}
                    type="button"
                    role="option"
                    aria-selected={index === active}
                    onClick={() => applySlash(item)}
                    onMouseEnter={() => setHighlight(index)}
                    className={join(
                      "flex w-full items-center gap-2.5 rounded-[7px] px-2.5 py-1.5 text-left text-xs",
                      index === active ? "bg-hover text-fg" : "text-fg-subtle",
                    )}
                  >
                    <span className="w-20 shrink-0 font-mono text-accent">{item.trigger}</span>
                    <span className="font-medium text-fg">{item.label}</span>
                    <span className="ml-auto hidden truncate text-[11px] text-fg-ghost sm:inline">{item.description}</span>
                  </button>
                ))}
              </div>
            )}

            {referenced.length > 0 && (
              <div className="flex flex-wrap gap-1.5 px-4 pt-2.5">
                {referenced.map((path) => (
                  <Chip key={path} tone="accent" className="h-5.5 gap-1">
                    <FileCode className="size-3 shrink-0" aria-hidden="true" />
                    <span className="truncate">{path}</span>
                    <button
                      type="button"
                      aria-label={`取消引用 ${path}`}
                      onClick={() => dropReference(path)}
                      className="text-accent/70 hover:text-accent"
                    >
                      <X className="size-2.5" aria-hidden="true" />
                    </button>
                  </Chip>
                ))}
              </div>
            )}

            <textarea
              ref={textarea}
              data-console-mode={mode}
              value={state.draft}
              onChange={onChange}
              onKeyDown={onKeyDown}
              rows={2}
              aria-label="提问输入框"
              placeholder={copy.placeholder}
              spellCheck={false}
              className="block max-h-48 min-h-[3.3rem] w-full resize-none bg-transparent px-4 pt-3 pb-1 text-[13.5px] leading-6 text-fg outline-none placeholder:text-fg-ghost [field-sizing:content] caret-accent"
            />

            <div className="flex items-center gap-1 px-2.5 pb-2.5 pt-0.5">
              <Button
                variant="ghost"
                size="icon"
                className="size-7 rounded-full"
                aria-label="引用文件"
                title="引用文件（输入 @）"
                onClick={() => insertTrigger("@")}
              >
                <AtSign className="size-3.5" aria-hidden="true" />
              </Button>
              <Button
                variant="ghost"
                size="icon"
                className="size-7 rounded-full"
                aria-label="快捷命令"
                title="快捷命令与模板（输入 /）"
                onClick={() => insertTrigger("/")}
              >
                <Slash className="size-3.5" aria-hidden="true" />
              </Button>
              <span
                className="ml-1 inline-flex h-6 items-center gap-1.5 rounded-full bg-pill px-2.5 text-[11px] font-medium text-fg-subtle"
                title={copy.description}
              >
                <ModeGlyph className="size-3 text-accent" aria-hidden="true" />
                {copy.modeLabel}
              </span>

              <span className="flex-1" />

              <button
                type="button"
                onClick={() => setNav("settings")}
                title="模型设置"
                className="inline-flex h-7 max-w-48 items-center gap-1 rounded-full px-2.5 font-mono text-[11.5px] text-fg-subtle transition-colors hover:bg-hover hover:text-fg"
              >
                <span className="truncate">{modelConfig.Model.trim() || "未配置模型"}</span>
                <ChevronDown className="size-3 shrink-0 text-fg-ghost" aria-hidden="true" />
              </button>

              {running ? (
                <button
                  type="button"
                  aria-label="停止"
                  title="停止回答"
                  onClick={() => void cancel(mode)}
                  className="inline-flex size-8 items-center justify-center rounded-full bg-warn-soft text-warn ring-1 ring-warn/35 transition-colors hover:bg-warn/25"
                >
                  <Square className="size-3 fill-current" aria-hidden="true" />
                </button>
              ) : (
                <button
                  type="button"
                  aria-label="发送"
                  title="发送（Enter）"
                  disabled={state.sending || state.draft.trim() === ""}
                  onClick={() => void send(mode)}
                  className="inline-flex size-8 items-center justify-center rounded-full bg-accent text-accent-fg shadow-[0_0_14px_-2px_var(--prism-accent)] transition-all hover:bg-accent-hover disabled:cursor-not-allowed disabled:opacity-35 disabled:shadow-none"
                >
                  <ArrowUp className="size-4" aria-hidden="true" />
                </button>
              )}
            </div>
          </div>
          </Beam>

          <p className="hidden items-center justify-center gap-2 text-[10.5px] text-fg-ghost sm:flex">
            <span>Enter 发送 · Shift+Enter 换行</span>
            <span>·</span>
            <span><Kbd className="h-4 min-w-4 px-1 text-[9.5px]">Ctrl+K</Kbd> 命令面板</span>
          </p>
        </div>
      </div>
    </section>
  );
}
