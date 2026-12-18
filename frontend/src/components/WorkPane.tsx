import { useEffect, useRef } from "react";
import type { PointerEvent as ReactPointerEvent } from "react";
import { AtSign, ChevronRight, Folder, PanelRightClose, X } from "lucide-react";

import { toolReasonLabel } from "../lib/errors";
import { basename } from "../lib/fileTree";
import { useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { FileGlyph } from "./FileGlyph";
import { FileTree } from "./FileTree";
import { Banner, Button, join } from "./ui";

/** ResizeHandle 是工作区左边缘的一条拖拽带：左右拖动改变工作区宽度。 */
function ResizeHandle() {
  const setWidth = useLayoutStore((store) => store.setWorkWidth);
  // 工作区贴着窗口右边缘，所以“窗口宽度 − 鼠标横坐标”就是它该有的宽度。
  const onPointerMove = (event: ReactPointerEvent<HTMLDivElement>): void => {
    if (event.currentTarget.hasPointerCapture(event.pointerId)) {
      setWidth(window.innerWidth - event.clientX);
    }
  };
  const onPointerUp = (event: ReactPointerEvent<HTMLDivElement>): void => {
    if (event.currentTarget.hasPointerCapture(event.pointerId)) {
      event.currentTarget.releasePointerCapture(event.pointerId);
    }
  };
  return (
    <div
      role="separator"
      aria-orientation="vertical"
      aria-label="调整工作区宽度"
      onPointerDown={(event) => event.currentTarget.setPointerCapture(event.pointerId)}
      onPointerMove={onPointerMove}
      onPointerUp={onPointerUp}
      className="absolute inset-y-0 left-0 z-10 w-1.5 -translate-x-1/2 cursor-col-resize"
    />
  );
}

function Breadcrumb({ path }: { path: string }) {
  return (
    <nav aria-label="文件位置" className="flex min-w-0 items-center gap-1">
      {path.split("/").map((part, index) => (
        <span key={index} className="flex min-w-0 items-center gap-1">
          {index > 0 && <ChevronRight className="size-3 shrink-0 text-fg-faint" aria-hidden="true" />}
          <span className="truncate">{part}</span>
        </span>
      ))}
    </nav>
  );
}

/** FilePreview 只读地显示一个文件，带行号；从阅档记录带着行号进来时会滚到那一行。 */
function FilePreview({ path }: { path: string }) {
  const project = useWorkspaceStore((store) => store.project);
  const lastMode = useWorkspaceStore((store) => store.lastMode);
  const appendMention = useWorkspaceStore((store) => store.appendMention);
  const preview = useLayoutStore((store) => store.previews[path] ?? null);
  const line = useLayoutStore((store) => (store.active === path ? store.line : 0));
  const scroller = useRef<HTMLDivElement>(null);

  useEffect(() => {
    if (line > 0 && preview !== null) {
      scroller.current?.querySelector(`[data-line="${line}"]`)?.scrollIntoView({ block: "center" });
    }
  }, [line, preview]);

  const lines = preview !== null && preview.code === "" ? preview.content.replace(/\n$/, "").split("\n") : [];
  return (
    <section aria-label={`文件预览 ${path}`} className="flex min-w-0 flex-1 flex-col">
      <div className="flex h-9 shrink-0 items-center gap-1 overflow-x-auto border-b border-line px-3 text-xs text-fg-subtle [scrollbar-width:none]">
        <Folder className="size-3.5 shrink-0" aria-hidden="true" />
        <Breadcrumb path={path} />
        <span className="w-2 shrink-0" />
        <Button
          variant="primary"
          size="small"
          disabled={project === null}
          onClick={() => appendMention(lastMode, path)}
          title="把这个文件的 @ 引用插进当前对话的输入框"
        >
          <AtSign className="size-3.5" aria-hidden="true" />
          引用到对话
        </Button>
      </div>
      <div ref={scroller} className="min-h-0 flex-1 overflow-auto py-1 font-mono text-[13px] leading-5">
        {preview === null ? (
          <p className="px-4 py-3 font-sans text-[13px] text-fg-subtle">正在读取…</p>
        ) : preview.code !== "" ? (
          <div className="p-3">
            <Banner tone="warn">无法预览：{toolReasonLabel(preview.code)}</Banner>
          </div>
        ) : (
          lines.map((text, index) => (
            <div key={index} data-line={index + 1} className={join("grid grid-cols-[3.25rem_minmax(0,1fr)] pr-3", line === index + 1 ? "bg-hover" : "hover:bg-surface")}>
              <span className="select-none pr-3 text-right text-fg-faint">{index + 1}</span>
              <span className="whitespace-pre">{text}</span>
            </div>
          ))
        )}
      </div>
      <div className="flex h-7 shrink-0 items-center gap-3 border-t border-line px-3 text-[11px] text-fg-faint">
        <span>只读预览</span>
        {preview !== null && preview.code === "" && <span>{lines.length} 行</span>}
        {preview?.truncated === true && <span className="text-brass-300">内容较长，只显示前一部分</span>}
      </div>
    </section>
  );
}

/** WorkPane 是右侧工作区：文件标签页、文件树与只读预览。打开、收起或调整宽度都不改变任何会话状态。 */
export function WorkPane() {
  const files = useWorkspaceStore((store) => store.files);
  const projectID = useWorkspaceStore((store) => store.project?.ProjectID);
  const workOpen = useLayoutStore((store) => store.workOpen && store.wide);
  const workWidth = useLayoutStore((store) => store.workWidth);
  const tabs = useLayoutStore((store) => store.tabs);
  const active = useLayoutStore((store) => store.active);
  const setWorkOpen = useLayoutStore((store) => store.setWorkOpen);
  const openFile = useLayoutStore((store) => store.openFile);
  const closeFile = useLayoutStore((store) => store.closeFile);
  const showFile = useLayoutStore((store) => store.showFile);
  if (!workOpen) {
    return null;
  }
  return (
    <aside aria-label="工作区" style={{ width: workWidth }} className="relative flex shrink-0 flex-col border-l border-line bg-base">
      <ResizeHandle />
      <div className="drag-region flex h-[46px] shrink-0 items-center gap-1 overflow-hidden border-b border-line px-2">
        {tabs.length === 0 && <span className="px-2 text-[13px] font-medium">文件</span>}
        {tabs.map((tab) => (
          <div key={tab} className={join("flex h-7 min-w-0 max-w-48 shrink-0 items-center rounded-md pr-0.5", tab === active ? "bg-card" : "hover:bg-hover")}>
            <button
              type="button"
              onClick={() => showFile(tab)}
              aria-current={tab === active ? "page" : undefined}
              title={tab}
              className={join("flex h-full min-w-0 flex-1 items-center gap-1.5 rounded-md px-2 text-xs", tab === active ? "text-fg" : "text-fg-subtle hover:text-fg")}
            >
              <FileGlyph path={tab} className="size-3.5 shrink-0" />
              <span className="truncate font-mono">{basename(tab)}</span>
            </button>
            <button
              type="button"
              onClick={() => closeFile(tab)}
              aria-label={`关闭 ${basename(tab)}`}
              title="关闭"
              className="flex size-5 shrink-0 items-center justify-center rounded-sm text-fg-faint hover:bg-hover hover:text-fg"
            >
              <X className="size-3" aria-hidden="true" />
            </button>
          </div>
        ))}
        <Button variant="ghost" size="icon" className="-mr-1 ml-auto" aria-label="收起工作区" title="收起工作区" onClick={() => setWorkOpen(false)}>
          <PanelRightClose className="size-4" aria-hidden="true" />
        </Button>
      </div>
      <div className="flex min-h-0 flex-1">
        <div className={join("flex min-h-0 flex-col", active === null ? "flex-1" : "w-48 shrink-0 border-r border-line")}>
          {/* 换了项目就换一棵树：上一个项目的折叠状态与筛选词不该带过去。 */}
          <FileTree key={projectID ?? "none"} files={files} active={active} onOpen={openFile} />
        </div>
        {active !== null && <FilePreview path={active} />}
      </div>
    </aside>
  );
}
