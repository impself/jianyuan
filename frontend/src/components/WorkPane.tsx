import { Suspense, lazy, useEffect, useRef, useState } from "react";
import { motion } from "framer-motion";
import {
  AtSign,
  Ban,
  Check,
  ChevronRight,
  CircleCheck,
  CircleSlash,
  Copy,
  FileCode,
  FileDiff,
  FileText,
  Folder,
  PanelRightClose,
  Pin,
  PinOff,
  ScanSearch,
  Terminal,
  X,
} from "lucide-react";
import { Tabs } from "radix-ui";
import { toast } from "sonner";

import { toolReasonLabel } from "../lib/errors";
import { basename } from "../lib/fileTree";
import { formatBytes } from "../lib/format";
import { langFromPath, tokenizeCode } from "../lib/highlight";
import type { HighlightToken } from "../lib/highlight";
import { traceTargetLabel } from "../lib/toolGroups";
import { TextureCard } from "../fx/TextureCard";
import type { InspectorTab } from "../stores/useLayoutStore";
import { useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { FileGlyph } from "./FileGlyph";
import { FileTree } from "./FileTree";
import { WindowControls } from "./Chrome";
import { CodePreviewSkeleton } from "./Skeleton";
import { Banner, Button, Chip, Spinner, join } from "./ui";

const DiffApprovalPanel = lazy(() =>
  import("./DiffApprovalPanel").then((mod) => ({ default: mod.DiffApprovalPanel })),
);

function Breadcrumb({ path }: { path: string }) {
  return (
    <nav aria-label="文件位置" className="flex min-w-0 items-center gap-1">
      {path.split("/").map((part, index) => (
        <span key={index} className="flex min-w-0 items-center gap-1">
          {index > 0 && <ChevronRight className="size-3 shrink-0 text-fg-ghost" aria-hidden="true" />}
          <span className="truncate font-mono text-[11px]">{part}</span>
        </span>
      ))}
    </nav>
  );
}

/** FilePreview：VS Code 同源 Shiki 语法高亮只读阅读器 + 行号定位光轨 + 一键复制。 */
function FilePreview({ path }: { path: string }) {
  const project = useWorkspaceStore((store) => store.project);
  const lastMode = useWorkspaceStore((store) => store.lastMode);
  const appendMention = useWorkspaceStore((store) => store.appendMention);
  const preview = useLayoutStore((store) => store.previews[path] ?? null);
  const line = useLayoutStore((store) => (store.active === path ? store.line : 0));
  const resolvedTheme = useLayoutStore((store) => store.resolvedTheme);
  const scroller = useRef<HTMLDivElement>(null);
  const [tokens, setTokens] = useState<HighlightToken[][] | null>(null);
  const [copied, setCopied] = useState(false);

  const cleanContent = preview !== null && preview.code === "" ? preview.content.replace(/\n$/, "") : "";
  const rawLines = preview !== null && preview.code === "" ? cleanContent.split("\n") : [];
  const lang = langFromPath(path);

  useEffect(() => {
    let active = true;
    if (preview === null || preview.code !== "" || lang === null) {
      setTokens(null);
      return;
    }
    void tokenizeCode(cleanContent, lang, resolvedTheme)
      .then((result) => {
        if (active) setTokens(result);
      })
      .catch(() => {
        if (active) setTokens(null);
      });
    return () => {
      active = false;
    };
  }, [cleanContent, lang, preview, resolvedTheme]);

  useEffect(() => {
    if (line > 0 && preview !== null) {
      scroller.current?.querySelector(`[data-line="${line}"]`)?.scrollIntoView({ block: "center" });
    }
  }, [line, preview]);

  const copyContent = async (): Promise<void> => {
    try {
      await navigator.clipboard.writeText(cleanContent);
      setCopied(true);
      toast.success(`已复制 ${basename(path)}`);
      setTimeout(() => setCopied(false), 1500);
    } catch {
      toast.error("复制失败");
    }
  };

  const lineColWidth = rawLines.length >= 10000 ? "grid-cols-[4rem_minmax(0,1fr)]" : "grid-cols-[3.25rem_minmax(0,1fr)]";

  return (
    <section aria-label={`文件预览 ${path}`} className="flex min-h-0 min-w-0 flex-1 flex-col">
      <div className="flex h-9 shrink-0 items-center gap-1.5 border-b border-line bg-pill/40 px-2.5 text-xs text-fg-subtle">
        <Folder className="size-3 shrink-0 text-fg-ghost" aria-hidden="true" />
        <Breadcrumb path={path} />
        <span className="flex-1" />
        {preview !== null && preview.code === "" && (
          <Button
            variant="ghost"
            size="icon"
            className="size-6 rounded-[6px]"
            aria-label="复制文件内容"
            title="复制全文"
            onClick={() => void copyContent()}
          >
            {copied ? <Check className="size-3 text-ok" aria-hidden="true" /> : <Copy className="size-3" aria-hidden="true" />}
          </Button>
        )}
        <Button
          variant="secondary"
          size="small"
          className="h-6 rounded-full px-2.5 text-[11px]"
          disabled={project === null}
          onClick={() => {
            appendMention(lastMode, path);
            toast.success(`已引用 @${basename(path)}`);
          }}
          title="把这个文件的 @ 引用插进当前对话输入框"
        >
          <AtSign className="size-3" aria-hidden="true" />
          引用
        </Button>
      </div>

      <div ref={scroller} className="prism-code-body min-h-0 flex-1 overflow-auto py-1.5 font-mono text-[12px] leading-[21px]">
        {preview === null ? (
          <CodePreviewSkeleton />
        ) : preview.code !== "" ? (
          <div className="p-3">
            <Banner tone="warn">无法预览：{toolReasonLabel(preview.code)}</Banner>
          </div>
        ) : (
          rawLines.map((text, index) => {
            const lineNum = index + 1;
            const focused = line === lineNum;
            const lineTokens = tokens?.[index];
            return (
              <div
                key={index}
                data-line={lineNum}
                className={join(
                  "grid pr-3 transition-colors",
                  lineColWidth,
                  focused ? "border-l-2 border-accent bg-accent-soft" : "border-l-2 border-transparent hover:bg-pill",
                )}
              >
                <span
                  className={join(
                    "num select-none pr-3 text-right text-[11px]",
                    focused ? "font-medium text-accent" : "text-fg-ghost",
                  )}
                >
                  {lineNum}
                </span>
                <span className="whitespace-pre text-fg">
                  {lineTokens !== undefined && lineTokens.length > 0
                    ? lineTokens.map((tok, tokIdx) => (
                        <span key={tokIdx} style={tok.color ? { color: tok.color } : undefined}>
                          {tok.content}
                        </span>
                      ))
                    : text}
                </span>
              </div>
            );
          })
        )}
      </div>

      <div className="flex h-6 shrink-0 items-center gap-3 border-t border-line bg-side px-3 text-[11px] text-fg-ghost">
        <span>只读预览</span>
        {lang !== null && <span className="font-mono text-fg-faint">{lang}</span>}
        {preview !== null && preview.code === "" && <span className="num">{rawLines.length} 行</span>}
        {preview?.truncated === true && <span className="text-warn">内容较长，仅显示前一部分</span>}
      </div>
    </section>
  );
}

function ToolInspector() {
  const tool = useLayoutStore((store) => store.selectedTool);
  const openFile = useLayoutStore((store) => store.openFile);
  if (tool === null) {
    return (
      <div className="flex flex-1 flex-col items-center justify-center gap-2 p-6 text-center text-xs text-fg-ghost">
        <ScanSearch className="size-5 text-fg-ghost" aria-hidden="true" />
        <p>在对话流展开「阅档记录」并点击任一条目的检视图标，即可在此查看结构化调用详情。</p>
      </div>
    );
  }
  const target = traceTargetLabel(tool);
  return (
    <div className="flex-1 space-y-3 overflow-y-auto p-3.5 text-xs">
      <div className="flex items-center gap-2">
        <span className="font-mono text-[13px] font-semibold text-fg">{tool.tool}</span>
        {tool.status === "ok" && (
          <Chip tone="ok">
            <CircleCheck className="size-3" aria-hidden="true" />
            已读
          </Chip>
        )}
        {tool.status === "denied" && (
          <Chip tone="warn">
            <Ban className="size-3" aria-hidden="true" />
            已拒绝
          </Chip>
        )}
        {tool.status === "running" && (
          <Chip tone="accent">
            <Spinner className="size-2.5" />
            执行中
          </Chip>
        )}
        {tool.status === "unreturned" && (
          <Chip>
            <CircleSlash className="size-3" aria-hidden="true" />
            未返回
          </Chip>
        )}
      </div>

      <dl className="prism-surface grid grid-cols-[5.5rem_minmax(0,1fr)] gap-y-2 rounded-[10px] border border-line p-3.5">
        <dt className="text-fg-faint">调用 ID</dt>
        <dd className="num truncate text-fg">{tool.callId || "—"}</dd>
        <dt className="text-fg-faint">目标路径</dt>
        <dd className="truncate font-mono text-fg">{target || "—"}</dd>
        <dt className="text-fg-faint">读取字节</dt>
        <dd className="num text-fg">{formatBytes(tool.bytes)}</dd>
        <dt className="text-fg-faint">是否截断</dt>
        <dd className={tool.truncated ? "text-warn" : "text-fg"}>{tool.truncated ? "是（超过单次读取上限）" : "否"}</dd>
        {tool.reason !== "" && (
          <>
            <dt className="text-fg-faint">拒绝原因</dt>
            <dd className="text-warn">{toolReasonLabel(tool.reason)}</dd>
          </>
        )}
      </dl>

      {tool.path !== "" && (
        <Button size="small" variant="secondary" onClick={() => openFile(tool.path, tool.startLine)}>
          <FileCode className="size-3.5" aria-hidden="true" />
          打开源码定位
        </Button>
      )}
    </div>
  );
}

function PlaceholderSlot({ icon: Icon, title, description }: { icon: typeof FileDiff; title: string; description: string }) {
  return (
    <div className="flex flex-1 flex-col items-center justify-center p-4">
      <TextureCard className="w-full max-w-sm" contentClassName="flex flex-col items-center gap-2.5 p-6 text-center">
        <span className="flex size-10 items-center justify-center rounded-[12px] border border-line bg-pill">
          <Icon className="size-4 text-fg-faint" aria-hidden="true" />
        </span>
        <h3 className="text-[13px] font-medium text-fg">{title}</h3>
        <p className="max-w-xs text-xs text-fg-subtle">{description}</p>
        <Chip>即将接入</Chip>
      </TextureCard>
    </div>
  );
}

const inspectorTabs: readonly { value: InspectorTab; label: string; icon: typeof FileCode }[] = [
  { value: "files", label: "源码", icon: FileCode },
  { value: "tool", label: "调用", icon: ScanSearch },
  { value: "diff", label: "Diff", icon: FileDiff },
  { value: "log", label: "日志", icon: Terminal },
  { value: "artifact", label: "产物", icon: FileText },
];

export function WorkPane() {
  const projectID = useWorkspaceStore((store) => store.project?.ProjectID);
  const tabs = useLayoutStore((store) => store.tabs);
  const active = useLayoutStore((store) => store.active);
  const inspectorTab = useLayoutStore((store) => store.inspectorTab);
  const inspectorPinned = useLayoutStore((store) => store.inspectorPinned);
  const setInspectorTab = useLayoutStore((store) => store.setInspectorTab);
  const setInspectorPinned = useLayoutStore((store) => store.setInspectorPinned);
  const setWorkOpen = useLayoutStore((store) => store.setWorkOpen);
  const openFile = useLayoutStore((store) => store.openFile);
  const closeFile = useLayoutStore((store) => store.closeFile);
  const showFile = useLayoutStore((store) => store.showFile);

  return (
    <aside aria-label="右侧检查器" className="flex h-full min-w-0 flex-col bg-base">
      <Tabs.Root
        value={inspectorTab}
        onValueChange={(value) => setInspectorTab(value as InspectorTab)}
        className="flex min-h-0 flex-1 flex-col"
      >
        <div className="drag-region flex h-[44px] shrink-0 items-center justify-between gap-1 border-b border-line bg-base/85 pl-2 backdrop-blur-md">
          <Tabs.List
            aria-label="检查器标签页"
            className="no-drag flex min-w-0 flex-1 items-center gap-0.5 overflow-x-auto [&::-webkit-scrollbar]:hidden"
          >
            {inspectorTabs.map((item) => {
              const Icon = item.icon;
              const isSelected = inspectorTab === item.value;
              return (
                <Tabs.Trigger
                  key={item.value}
                  value={item.value}
                  className={join(
                    "relative inline-flex h-7 shrink-0 items-center gap-1 rounded-[7px] px-2 text-xs transition-colors",
                    isSelected ? "font-medium text-accent" : "text-fg-subtle hover:bg-pill hover:text-fg",
                  )}
                >
                  {isSelected && (
                    <motion.span
                      layoutId="inspector-tab-pill"
                      transition={{ type: "spring", stiffness: 500, damping: 40 }}
                      aria-hidden="true"
                      className="absolute inset-0 rounded-[7px] bg-hover shadow-[var(--prism-specular)]"
                    />
                  )}
                  <span className="relative z-10 flex items-center gap-1">
                    <Icon className="size-3 shrink-0" aria-hidden="true" />
                    <span>{item.label}</span>
                  </span>
                </Tabs.Trigger>
              );
            })}
          </Tabs.List>

          <div className="no-drag flex shrink-0 items-center gap-0.5">
            <Button
              variant="ghost"
              size="icon"
              className={join("size-7 rounded-[7px]", inspectorPinned && "bg-accent-soft text-accent")}
              aria-label={inspectorPinned ? "取消固定当前标签" : "固定当前标签"}
              aria-pressed={inspectorPinned}
              title={inspectorPinned ? "已固定：切换项目时保持当前检查器标签" : "固定当前标签"}
              onClick={() => setInspectorPinned(!inspectorPinned)}
            >
              {inspectorPinned ? <Pin className="size-3.5" aria-hidden="true" /> : <PinOff className="size-3.5" aria-hidden="true" />}
            </Button>
            <Button
              variant="ghost"
              size="icon"
              className="size-7 rounded-[7px]"
              aria-label="收起检查器"
              title="收起检查器（Ctrl+J）"
              onClick={() => setWorkOpen(false)}
            >
              <PanelRightClose className="size-3.5" aria-hidden="true" />
            </Button>
            <span className="mx-1 h-4 w-px bg-line" aria-hidden="true" />
            <WindowControls />
          </div>
        </div>

        <Tabs.Content value="files" className="flex min-h-0 flex-1 flex-col outline-none">
          {tabs.length > 0 && (
            <div className="flex h-8 shrink-0 items-center gap-1 overflow-x-auto border-b border-line bg-side px-2">
              {tabs.map((tab) => (
                <div
                  key={tab}
                  className={join(
                    "flex h-6 max-w-44 shrink-0 items-center rounded-[6px] pr-0.5 transition-colors",
                    tab === active
                      ? "bg-hover text-fg shadow-[var(--prism-specular)]"
                      : "text-fg-subtle hover:bg-pill hover:text-fg",
                  )}
                >
                  <button
                    type="button"
                    onClick={() => showFile(tab)}
                    aria-current={tab === active ? "page" : undefined}
                    title={tab}
                    className="flex h-full min-w-0 flex-1 items-center gap-1.5 px-2 text-[11px]"
                  >
                    <FileGlyph path={tab} className="size-3 shrink-0" />
                    <span className="truncate font-mono">{basename(tab)}</span>
                  </button>
                  <button
                    type="button"
                    onClick={() => closeFile(tab)}
                    aria-label={`关闭 ${basename(tab)}`}
                    className="flex size-4 shrink-0 items-center justify-center rounded-[4px] text-fg-ghost hover:bg-hover hover:text-fg"
                  >
                    <X className="size-2.5" aria-hidden="true" />
                  </button>
                </div>
              ))}
            </div>
          )}

          <div className="flex min-h-0 flex-1">
            <div className={join("flex min-h-0 flex-col bg-side/50", active === null ? "flex-1" : "w-44 shrink-0 border-r border-line")}>
              <FileTree key={projectID ?? "none"} active={active} onOpen={openFile} />
            </div>
            {active !== null && <FilePreview path={active} />}
          </div>
        </Tabs.Content>

        <Tabs.Content value="tool" className="flex min-h-0 flex-1 flex-col outline-none">
          <ToolInspector />
        </Tabs.Content>

        <Tabs.Content value="diff" className="flex min-h-0 flex-1 flex-col outline-none">
          <Suspense
            fallback={
              <div className="flex flex-1 items-center justify-center gap-2 text-xs text-fg-ghost">
                <Spinner className="size-3.5" />
                <span>加载 Diff 审批面板…</span>
              </div>
            }
          >
            <DiffApprovalPanel />
          </Suspense>
        </Tabs.Content>

        <Tabs.Content value="log" className="flex min-h-0 flex-1 flex-col outline-none">
          <PlaceholderSlot
            icon={Terminal}
            title="容器终端与运行日志"
            description="Docker / Podman 隔离终端与实时日志流（xterm.js）随阶段 2 接入。"
          />
        </Tabs.Content>

        <Tabs.Content value="artifact" className="flex min-h-0 flex-1 flex-col outline-none">
          <PlaceholderSlot
            icon={FileText}
            title="审计证据与报告产物"
            description="PoC 日志、反证对比与冻结报告预览随阶段 4 接入。"
          />
        </Tabs.Content>
      </Tabs.Root>
    </aside>
  );
}
