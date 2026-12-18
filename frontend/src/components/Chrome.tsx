import { useEffect, useState } from "react";
import type { ComponentType, ReactNode } from "react";
import { Events, Window } from "@wailsio/runtime";
import {
  CircleCheck,
  Code2,
  Copy,
  Folder,
  FolderCog,
  FolderGit2,
  FolderOpen,
  GitBranch,
  Info,
  ListChecks,
  Loader2,
  Minus,
  PanelLeft,
  Settings,
  ShieldAlert,
  Square,
  X,
} from "lucide-react";

import { describeError } from "../lib/errors";
import { relativeTime } from "../lib/format";
import { useLayoutStore } from "../stores/useLayoutStore";
import type { Mode, NavKey } from "../stores/useWorkspaceStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Button, Pill, Spinner, join } from "./ui";

const containerHint = "容器隔离在阶段 2 接入 Docker / Podman；当前只支持只读对话与受控编辑。";

/** report 把一次窗口操作失败的原因报到界面的错误条上。 */
function report(what: string, error: unknown): void {
  useWorkspaceStore.setState({ error: `${what}失败：` + describeError(error) });
}

// 悬停色由每个按钮自己给（见下面的 controlHover）：关闭键是红的，其余是浅灰。同一个属性写两个类，生效的取决于样式表顺序。
const controlClass = "no-drag flex h-[46px] w-11 shrink-0 items-center justify-center text-fg-subtle transition-colors duration-150 motion-reduce:transition-none";
const controlHover = "hover:bg-hover hover:text-fg";

/** WindowControls 是自绘的最小化、最大化/还原、关闭按钮：窗口没有系统标题栏。 */
export function WindowControls() {
  const [maximised, setMaximised] = useState(false);

  // 以窗口自己的事件为准：拖到屏幕边缘贴靠、双击标题区都会改最大化，按钮上的图标要跟着变。
  useEffect(() => {
    const refresh = (): void => {
      Window.IsMaximised().then(setMaximised, (error: unknown) => report("读取窗口状态", error));
    };
    const offs = ["common:WindowMaximise", "common:WindowUnMaximise", "common:WindowRestore"].map((name) => Events.On(name, refresh));
    refresh();
    return () => {
      for (const off of offs) {
        off();
      }
    };
  }, []);

  return (
    <div className="no-drag flex shrink-0 items-center">
      <button
        type="button"
        aria-label="最小化"
        title="最小化"
        onClick={() => void Window.Minimise().catch((error: unknown) => report("最小化窗口", error))}
        className={join(controlClass, controlHover)}
      >
        <Minus className="size-4" aria-hidden="true" />
      </button>
      <button
        type="button"
        aria-label={maximised ? "还原" : "最大化"}
        title={maximised ? "还原" : "最大化"}
        onClick={() => void Window.ToggleMaximise().catch((error: unknown) => report("最大化窗口", error))}
        className={join(controlClass, controlHover)}
      >
        {maximised ? <Copy className="size-3.5 -scale-x-100" aria-hidden="true" /> : <Square className="size-3.5" aria-hidden="true" />}
      </button>
      <button
        type="button"
        aria-label="关闭窗口"
        title="关闭窗口"
        onClick={() => void Window.Close().catch((error: unknown) => report("关闭窗口", error))}
        className={join(controlClass, "hover:bg-red-600 hover:text-white")}
      >
        <X className="size-4" aria-hidden="true" />
      </button>
    </div>
  );
}

const rowClass =
  "flex h-8 w-full items-center gap-2 rounded-md px-2 text-left text-[13px] transition-colors duration-150 motion-reduce:transition-none";

interface RowProps {
  /** navKey 是这一行对应的页面；验收与测试靠它定位，不依赖显示文字。 */
  navKey?: NavKey;
  active?: boolean;
  onClick: () => void;
  disabled?: boolean;
  title?: string;
  children: ReactNode;
}

/** Row 是侧边栏里的一行入口；选中时用一层浅色衬底标出。 */
function Row({ navKey, active = false, onClick, disabled, title, children }: RowProps) {
  return (
    <button
      type="button"
      data-nav={navKey}
      aria-current={active ? "page" : undefined}
      onClick={onClick}
      disabled={disabled}
      title={title}
      className={join(rowClass, active ? "bg-hover text-fg" : "text-fg-subtle hover:bg-surface hover:text-fg", disabled && "cursor-not-allowed opacity-40")}
    >
      {children}
    </button>
  );
}

function Section({ title, actions }: { title: string; actions?: ReactNode }) {
  return (
    <div className="flex h-7 items-center justify-between pl-2 pr-0.5 text-xs text-fg-faint">
      <span>{title}</span>
      {actions}
    </div>
  );
}

const modeIcon: Record<Mode, ComponentType<{ className?: string }>> = { coding: Code2, audit: ShieldAlert };
const modeColor: Record<Mode, string> = { coding: "text-jade-400", audit: "text-cinnabar-400" };

/** Sidebar 是左侧栏：打开项目、任务、编码与审计两个工作台、最近项目；底部是版本与设置。
 * 点哪里只改当前显示的页面，不动任何会话状态。 */
export function Sidebar() {
  const open = useLayoutStore((store) => store.sidebarOpen);
  const nav = useWorkspaceStore((store) => store.nav);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const project = useWorkspaceStore((store) => store.project);
  const recent = useWorkspaceStore((store) => store.recent);
  const busy = useWorkspaceStore((store) => store.busy);
  const version = useWorkspaceStore((store) => store.version);
  const codingBusy = useWorkspaceStore((store) => store.modes.coding.activeTaskID !== null);
  const auditBusy = useWorkspaceStore((store) => store.modes.audit.activeTaskID !== null);
  const openFolder = useWorkspaceStore((store) => store.openFolder);
  const openPath = useWorkspaceStore((store) => store.openPath);
  const setSidebarOpen = useLayoutStore((store) => store.setSidebarOpen);
  if (!open) {
    return null;
  }

  const modeRow = (mode: Mode, label: string, running: boolean): ReactNode => {
    const Icon = modeIcon[mode];
    return (
      <Row navKey={mode} active={nav === mode} onClick={() => setNav(mode)}>
        <Icon className={join("size-4 shrink-0", modeColor[mode])} aria-hidden="true" />
        <span className="flex-1 truncate">{label}</span>
        {running ? (
          <Loader2 className="size-3.5 shrink-0 animate-spin text-fg-subtle motion-reduce:animate-none" aria-label="有提问正在进行" />
        ) : (
          <span className={join("size-1.5 shrink-0 rounded-full", mode === "coding" ? "bg-jade-400" : "bg-cinnabar-400")} aria-hidden="true" />
        )}
      </Row>
    );
  };

  return (
    <aside aria-label="侧边栏" className="no-drag flex w-60 shrink-0 flex-col border-r border-line bg-side">
      <div className="drag-region flex h-[46px] shrink-0 items-center gap-2 px-3">
        <span className="flex size-5 shrink-0 items-center justify-center rounded-[5px] bg-cinnabar-500 text-[11px] leading-none font-bold text-white" aria-hidden="true">
          鉴
        </span>
        <span className="text-[13px] font-medium">源鉴</span>
        <Button variant="ghost" size="icon" className="-mr-1.5 ml-auto" aria-label="收起侧边栏" title="收起侧边栏" onClick={() => setSidebarOpen(false)}>
          <PanelLeft className="size-4" aria-hidden="true" />
        </Button>
      </div>

      <div className="px-2">
        <Row onClick={() => void openFolder()} disabled={busy} title="打开一个本地文件夹或 Git 仓库（Ctrl+O）">
          <FolderOpen className="size-4 shrink-0" aria-hidden="true" />
          <span className="flex-1">打开项目</span>
          <kbd className="rounded-sm border border-line px-1 font-sans text-[11px] leading-4 text-fg-faint">Ctrl+O</kbd>
        </Row>
        <Row navKey="tasks" active={nav === "tasks"} onClick={() => setNav("tasks")}>
          <ListChecks className="size-4 shrink-0" aria-hidden="true" />
          <span>任务</span>
        </Row>
      </div>

      <nav aria-label="主导航" className="no-drag min-h-0 flex-1 overflow-y-auto px-2 pb-2">
        <Section title="工作台" />
        {modeRow("coding", "编码", codingBusy)}
        {modeRow("audit", "审计", auditBusy)}
        <Section
          title="项目"
          actions={
            <Button
              variant="ghost"
              size="icon"
              data-nav="projects"
              aria-current={nav === "projects" ? "page" : undefined}
              aria-label="项目管理"
              title="打开、重新扫描与读取范围"
              className={join(nav === "projects" && "bg-hover text-fg")}
              onClick={() => setNav("projects")}
            >
              <FolderCog className="size-4" aria-hidden="true" />
            </Button>
          }
        />
        {recent.length === 0 ? (
          <p className="px-2 py-1 text-[13px] text-fg-faint">还没有登记过项目。</p>
        ) : (
          recent.map((item) => {
            const ItemIcon = item.IsGitRepo ? FolderGit2 : Folder;
            return (
              <Row
                key={item.ProjectID}
                active={item.ProjectID === project?.ProjectID}
                disabled={busy}
                title={item.ProjectID === project?.ProjectID ? `${item.RootPath}（当前项目：查看重新扫描与读取范围）` : item.RootPath}
                // 点当前项目只是去看它的详情；重新扫描要花时间，不该因为误点一下就发生。
                onClick={() => (item.ProjectID === project?.ProjectID ? setNav("projects") : void openPath(item.RootPath))}
              >
                <ItemIcon className="size-4 shrink-0" aria-hidden="true" />
                <span className="min-w-0 flex-1 truncate">{item.Name}</span>
                <span className="shrink-0 text-[11px] text-fg-faint">{relativeTime(item.UpdatedAt)}</span>
              </Row>
            );
          })
        )}
      </nav>

      <div className="flex h-11 shrink-0 items-center gap-2 border-t border-line px-3">
        <span className="flex size-6 shrink-0 items-center justify-center rounded-full bg-raise text-[11px] font-semibold text-fg" aria-hidden="true">
          鉴
        </span>
        <span className="text-[13px]">源鉴</span>
        <span className="font-mono text-[11px] text-fg-faint">v{version}</span>
        <Button
          variant="ghost"
          size="icon"
          data-nav="settings"
          aria-current={nav === "settings" ? "page" : undefined}
          aria-label="设置"
          title="设置"
          className={join("-mr-1.5 ml-auto", nav === "settings" && "bg-hover text-fg")}
          onClick={() => setNav("settings")}
        >
          <Settings className="size-4" aria-hidden="true" />
        </Button>
      </div>
    </aside>
  );
}

interface PaneHeaderProps {
  icon: ComponentType<{ className?: string }>;
  title: ReactNode;
  actions?: ReactNode;
}

/** PaneHeader 是中间栏顶部的一条：当前页面的标题、项目与锁定的版本、这一页的操作，兼作窗口的拖拽区。 */
export function PaneHeader({ icon: Icon, title, actions }: PaneHeaderProps) {
  const project = useWorkspaceStore((store) => store.project);
  const revision = useWorkspaceStore((store) => store.revision);
  const fileCount = useWorkspaceStore((store) => store.files.length);
  const busy = useWorkspaceStore((store) => store.busy);
  const sidebarOpen = useLayoutStore((store) => store.sidebarOpen);
  const setSidebarOpen = useLayoutStore((store) => store.setSidebarOpen);
  const commit = (revision?.CommitOID ?? "").slice(0, 7);
  return (
    <header aria-label="工作区标题栏" className="drag-region flex h-[46px] shrink-0 items-center gap-2 border-b border-line pl-3">
      {!sidebarOpen && (
        <Button variant="ghost" size="icon" className="-ml-1.5" aria-label="展开侧边栏" title="展开侧边栏" onClick={() => setSidebarOpen(true)}>
          <PanelLeft className="size-4" aria-hidden="true" />
        </Button>
      )}
      <span className="flex shrink-0 items-center gap-2 text-[13px] font-medium">
        <Icon className="size-4 shrink-0 text-fg-subtle" aria-hidden="true" />
        {title}
      </span>
      {busy ? (
        <Pill>
          <Spinner />
          正在更新文件清单…
        </Pill>
      ) : project !== null && revision !== null ? (
        <Pill title={project.IsGitRepo ? "当前项目，以及它锁定的分支与提交" : "当前项目不是 Git 仓库"}>
          {project.IsGitRepo ? <GitBranch className="size-3.5 shrink-0" aria-hidden="true" /> : <Folder className="size-3.5 shrink-0" aria-hidden="true" />}
          <span className="truncate font-medium">{project.Name}</span>
          <span className="shrink-0 text-fg-faint">·</span>
          <span className="truncate font-mono">{project.IsGitRepo ? `${revision.GitBranch ?? "游离 HEAD"} @ ${commit === "" ? "尚无提交" : commit}` : "普通文件夹"}</span>
          <span className="shrink-0 text-fg-faint">·</span>
          <CircleCheck className="size-3.5 shrink-0 text-jade-400" aria-hidden="true" />
          已锁定 {fileCount} 个可读文件
        </Pill>
      ) : (
        <span className="truncate text-[13px] text-fg-faint">未打开项目</span>
      )}
      <span className="flex-1" />
      <Pill title={containerHint} className="@max-[1100px]:hidden">
        <Info className="size-3.5 shrink-0" aria-hidden="true" />
        容器未启用
      </Pill>
      {actions}
      <WindowControls />
    </header>
  );
}
