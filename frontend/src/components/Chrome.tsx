import { useEffect, useState } from "react";
import type { ComponentType, ReactNode } from "react";
import { Events, Window } from "@wailsio/runtime";
import { motion } from "framer-motion";
import {
  AlertTriangle,
  BookOpen,
  CircleCheck,
  Code2,
  Copy,
  Eye,
  EyeOff,
  Folder,
  FolderCog,
  FolderGit2,
  FolderOpen,
  GitBranch,
  Info,
  ListChecks,
  Loader2,
  Minus,
  Moon,
  PanelLeft,
  Search,
  Settings,
  ShieldAlert,
  Square,
  Sun,
  X,
} from "lucide-react";

import { describeError } from "../lib/errors";
import { relativeTime } from "../lib/format";
import { redactPath } from "../lib/redact";
import { formatContainerBadge } from "../lib/sandbox";
import { useLayoutStore } from "../stores/useLayoutStore";
import type { Mode, NavKey } from "../stores/useWorkspaceStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Button, Kbd, Pill, Spinner, join } from "./ui";

function report(what: string, error: unknown): void {
  useWorkspaceStore.setState({ error: `${what}失败：` + describeError(error) });
}

const controlClass =
  "no-drag flex h-[44px] w-10 shrink-0 items-center justify-center text-fg-subtle transition-colors duration-150 motion-reduce:transition-none";
const controlHover = "hover:bg-hover hover:text-fg";

export function WindowControls() {
  const [maximised, setMaximised] = useState(false);
  const [closing, setClosing] = useState(false);
  const flushAllDrafts = useWorkspaceStore((store) => store.flushAllDrafts);

  const close = async (): Promise<void> => {
    setClosing(true);
    try {
      if (await flushAllDrafts()) await Window.Close();
    } catch (error) {
      report("关闭窗口", error);
    } finally {
      setClosing(false);
    }
  };

  useEffect(() => {
    const refresh = (): void => {
      Window.IsMaximised().then(setMaximised, (error: unknown) => report("读取窗口状态", error));
    };
    const offs = ["common:WindowMaximise", "common:WindowUnMaximise", "common:WindowRestore"].map((name) =>
      Events.On(name, refresh),
    );
    refresh();
    return () => {
      for (const off of offs) off();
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
        <Minus className="size-3.5" aria-hidden="true" />
      </button>
      <button
        type="button"
        aria-label={maximised ? "还原" : "最大化"}
        title={maximised ? "还原" : "最大化"}
        onClick={() => void Window.ToggleMaximise().catch((error: unknown) => report("最大化窗口", error))}
        className={join(controlClass, controlHover)}
      >
        {maximised ? <Copy className="size-3 -scale-x-100" aria-hidden="true" /> : <Square className="size-3" aria-hidden="true" />}
      </button>
      <button
        type="button"
        aria-label="关闭窗口"
        title="关闭窗口"
        disabled={closing}
        onClick={() => void close()}
        className={join(controlClass, "hover:bg-bad hover:text-accent-fg")}
      >
        <X className="size-3.5" aria-hidden="true" />
      </button>
    </div>
  );
}

const rowClass =
  "relative flex h-8 w-full items-center gap-2.5 rounded-[8px] px-2.5 text-left text-[13px] transition-colors duration-150 motion-reduce:transition-none";

interface RowProps {
  navKey?: NavKey;
  active?: boolean;
  pillId?: string;
  onClick: () => void;
  disabled?: boolean;
  title?: string;
  children: ReactNode;
}

function Row({ navKey, active = false, pillId, onClick, disabled, title, children }: RowProps) {
  return (
    <button
      type="button"
      data-nav={navKey}
      aria-current={active ? "page" : undefined}
      onClick={onClick}
      disabled={disabled}
      title={title}
      className={join(
        rowClass,
        active ? "font-medium text-fg" : "text-fg-subtle hover:bg-pill hover:text-fg",
        disabled && "cursor-not-allowed opacity-40",
      )}
    >
      {active && pillId !== undefined && (
        <motion.span
          layoutId={pillId}
          transition={{ type: "spring", stiffness: 480, damping: 38 }}
          aria-hidden="true"
          className="absolute inset-0 -z-0 rounded-[8px] bg-hover shadow-[var(--prism-specular)]"
        />
      )}
      <span className="relative z-10 flex w-full min-w-0 items-center gap-2.5">{children}</span>
    </button>
  );
}

function Section({ title, actions }: { title: string; actions?: ReactNode }) {
  return (
    <div className="mt-3.5 mb-1 flex h-6 items-center justify-between pl-2.5 pr-1 text-[11px] font-medium tracking-wide text-fg-faint">
      <span>{title}</span>
      {actions}
    </div>
  );
}

const modeIcon: Record<Mode, ComponentType<{ className?: string }>> = { coding: Code2, audit: ShieldAlert };

/** Sidebar 左侧导航栏（Obsidian Prism 深邃侧栏层次 + 柔和选中态）。 */
export function Sidebar() {
  const nav = useWorkspaceStore((store) => store.nav);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const project = useWorkspaceStore((store) => store.project);
  const recent = useWorkspaceStore((store) => store.recent);
  const busy = useWorkspaceStore((store) => store.busy);
  const version = useWorkspaceStore((store) => store.version);
  const coding = useWorkspaceStore((store) => store.modes.coding);
  const audit = useWorkspaceStore((store) => store.modes.audit);
  const openFolder = useWorkspaceStore((store) => store.openFolder);
  const openPath = useWorkspaceStore((store) => store.openPath);

  const setSidebarOpen = useLayoutStore((store) => store.setSidebarOpen);
  const resolvedTheme = useLayoutStore((store) => store.resolvedTheme);
  const setTheme = useLayoutStore((store) => store.setTheme);
  const privacyMode = useLayoutStore((store) => store.privacyMode);
  const togglePrivacyMode = useLayoutStore((store) => store.togglePrivacyMode);

  const activeTasks = (coding.activeTaskID !== null ? 1 : 0) + (audit.activeTaskID !== null ? 1 : 0);
  const erroredTasks = (coding.error !== null ? 1 : 0) + (audit.error !== null ? 1 : 0);

  const modeRow = (mode: Mode, label: string, state: typeof coding): ReactNode => {
    const Icon = modeIcon[mode];
    const isRunning = state.activeTaskID !== null;
    const hasError = state.error !== null;
    const isActive = nav === mode;
    return (
      <Row navKey={mode} active={isActive} pillId="sidebar-nav-pill" onClick={() => setNav(mode)}>
        <Icon className={join("size-4 shrink-0", isActive ? "text-accent" : "text-fg-faint")} aria-hidden="true" />
        <span className="flex-1 truncate">{label}</span>
        {isRunning ? (
          <Loader2 className="size-3.5 shrink-0 animate-spin text-accent motion-reduce:animate-none" aria-label="运行中" />
        ) : hasError ? (
          <AlertTriangle className="size-3.5 shrink-0 text-bad" aria-label="存在异常" />
        ) : (
          <span className="num text-[11px] text-fg-ghost">{state.turns.length}</span>
        )}
      </Row>
    );
  };

  return (
    <aside aria-label="侧边栏" className="no-drag flex h-full flex-col bg-side">
      <div className="drag-region flex h-[44px] shrink-0 items-center gap-2.5 px-3.5">
        <span
          className="flex size-5.5 shrink-0 items-center justify-center rounded-[6px] bg-accent text-[11px] leading-none font-bold text-accent-fg shadow-[0_0_12px_-2px_var(--prism-accent)]"
          aria-hidden="true"
        >
          鉴
        </span>
        <span className="text-[13.5px] font-semibold tracking-tight text-fg">源鉴</span>
        <span className="num text-[10px] text-fg-ghost">v{version || "—"}</span>
        <Button
          variant="ghost"
          size="icon"
          className="-mr-1.5 ml-auto size-7 rounded-[7px]"
          aria-label="收起侧边栏"
          title="收起侧边栏（Ctrl+B）"
          onClick={() => setSidebarOpen(false)}
        >
          <PanelLeft className="size-3.5" aria-hidden="true" />
        </Button>
      </div>

      <div className="space-y-0.5 px-2.5 pt-1">
        <Row onClick={() => void openFolder()} disabled={busy} title="打开本地文件夹或 Git 仓库（Ctrl+O）">
          <FolderOpen className="size-4 shrink-0 text-fg-faint" aria-hidden="true" />
          <span className="flex-1">打开项目</span>
          <Kbd>Ctrl+O</Kbd>
        </Row>
        <Row navKey="tasks" active={nav === "tasks"} pillId="sidebar-nav-pill" onClick={() => setNav("tasks")}>
          <ListChecks className={join("size-4 shrink-0", nav === "tasks" ? "text-accent" : "text-fg-faint")} aria-hidden="true" />
          <span className="flex-1">任务队列</span>
          {activeTasks > 0 && (
            <span className="num rounded-full bg-accent-soft px-1.5 text-[10px] text-accent">{activeTasks}</span>
          )}
          {erroredTasks > 0 && (
            <span className="num rounded-full bg-bad-soft px-1.5 text-[10px] text-bad">{erroredTasks}</span>
          )}
        </Row>
      </div>

      <nav aria-label="主导航" className="no-drag min-h-0 flex-1 overflow-y-auto px-2.5 pb-2">
        <Section title="并行工作台" />
        <div className="space-y-0.5">
          {modeRow("coding", "编码工作台", coding)}
          {modeRow("audit", "安全审计", audit)}
        </div>

        <Section
          title="项目与工作区"
          actions={
            <Button
              variant="ghost"
              size="icon"
              data-nav="projects"
              aria-current={nav === "projects" ? "page" : undefined}
              aria-label="项目管理"
              title="打开、重新扫描与读取范围"
              className={join("size-6 rounded-[6px]", nav === "projects" && "bg-accent-soft text-accent")}
              onClick={() => setNav("projects")}
            >
              <FolderCog className="size-3.5" aria-hidden="true" />
            </Button>
          }
        />
        <div className="space-y-0.5">
          {recent.length === 0 ? (
            <p className="px-2.5 py-1.5 text-xs text-fg-ghost">还没有登记过项目。</p>
          ) : (
            recent.map((item) => {
              const ItemIcon = item.IsGitRepo ? FolderGit2 : Folder;
              const isCurrent = item.ProjectID === project?.ProjectID;
              const displayPath = redactPath(item.RootPath, privacyMode);
              return (
                <Row
                  key={item.ProjectID}
                  active={isCurrent}
                  pillId="sidebar-project-pill"
                  disabled={busy}
                  title={isCurrent ? `${displayPath}（当前项目：点击查看详情）` : displayPath}
                  onClick={() => (isCurrent ? setNav("projects") : void openPath(item.RootPath))}
                >
                  <ItemIcon className={join("size-3.5 shrink-0", isCurrent ? "text-accent" : "text-fg-faint")} aria-hidden="true" />
                  <span className="min-w-0 flex-1 truncate">{item.Name}</span>
                  <span className="num shrink-0 text-[10px] text-fg-ghost">{relativeTime(item.UpdatedAt)}</span>
                </Row>
              );
            })
          )}
        </div>

        <Section title="知识与扩展" />
        <div className="space-y-0.5">
          <Row navKey="settings" active={false} onClick={() => setNav("settings")} title="L1–L4 知识库与 Skills 随阶段 2/3 接入">
            <BookOpen className="size-3.5 shrink-0 text-fg-ghost" aria-hidden="true" />
            <span className="flex-1 truncate">知识与 Skill</span>
            <span className="text-[10px] text-fg-ghost">规划中</span>
          </Row>
        </div>
      </nav>

      <div className="flex h-10 shrink-0 items-center gap-1 border-t border-line px-2.5">
        <Button
          variant="ghost"
          size="icon"
          className="size-7 rounded-[7px]"
          aria-label="切换明暗主题"
          title={resolvedTheme === "dark" ? "切换为浅色主题" : "切换为深色主题"}
          onClick={() => setTheme(resolvedTheme === "dark" ? "light" : "dark")}
        >
          {resolvedTheme === "dark" ? <Sun className="size-3.5" aria-hidden="true" /> : <Moon className="size-3.5" aria-hidden="true" />}
        </Button>
        <Button
          variant="ghost"
          size="icon"
          className={join("size-7 rounded-[7px]", privacyMode && "bg-warn-soft text-warn")}
          aria-label={privacyMode ? "关闭隐私脱敏" : "开启隐私脱敏"}
          aria-pressed={privacyMode}
          title="隐私脱敏（Ctrl+Shift+P）"
          onClick={togglePrivacyMode}
        >
          {privacyMode ? <EyeOff className="size-3.5" aria-hidden="true" /> : <Eye className="size-3.5" aria-hidden="true" />}
        </Button>
        <Button
          variant="ghost"
          size="icon"
          data-nav="settings"
          aria-current={nav === "settings" ? "page" : undefined}
          aria-label="设置"
          title="外观色板与设置"
          className={join("ml-auto size-7 rounded-[7px]", nav === "settings" && "bg-accent-soft text-accent")}
          onClick={() => setNav("settings")}
        >
          <Settings className="size-3.5" aria-hidden="true" />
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

/** PaneHeader 顶部精简光学上下文条（44px 高），边缘带克制半透明底。 */
export function PaneHeader({ icon: Icon, title, actions }: PaneHeaderProps) {
  const project = useWorkspaceStore((store) => store.project);
  const revision = useWorkspaceStore((store) => store.revision);
  const fileCount = useWorkspaceStore((store) => store.files.length);
  const busy = useWorkspaceStore((store) => store.busy);
  const sidebarOpen = useLayoutStore((store) => store.sidebarOpen);
  const setSidebarOpen = useLayoutStore((store) => store.setSidebarOpen);
  const setCommandOpen = useLayoutStore((store) => store.setCommandOpen);
  const setTerminalOpen = useLayoutStore((store) => store.setTerminalOpen);
  const containerRuntime = useWorkspaceStore((store) => store.containerRuntime);
  const containerBadge = formatContainerBadge(containerRuntime);
  const commit = (revision?.CommitOID ?? "").slice(0, 7);

  return (
    <header
      aria-label="工作区标题栏"
      className="drag-region flex h-[44px] shrink-0 items-center gap-2 border-b border-line bg-base/80 pl-3 backdrop-blur-md"
    >
      {!sidebarOpen && (
        <Button
          variant="ghost"
          size="icon"
          className="-ml-1 size-7 rounded-[7px]"
          aria-label="展开侧边栏"
          title="展开侧边栏（Ctrl+B）"
          onClick={() => setSidebarOpen(true)}
        >
          <PanelLeft className="size-3.5" aria-hidden="true" />
        </Button>
      )}
      <span className="flex shrink-0 items-center gap-1.5 text-[13.5px] font-semibold text-fg">
        <Icon className="size-4 shrink-0 text-accent" aria-hidden="true" />
        {title}
      </span>

      <span className="mx-0.5 h-3.5 w-px shrink-0 bg-line" aria-hidden="true" />

      {busy ? (
        <Pill>
          <Spinner />
          正在准备工作区…
        </Pill>
      ) : project !== null ? (
        <Pill
          className="max-w-[420px]"
          title={revision === null ? "工作区已打开，尚未锁定版本" : "当前项目与锁定的版本"}
        >
          {project.IsGitRepo ? (
            <GitBranch className="size-3 shrink-0 text-accent" aria-hidden="true" />
          ) : (
            <Folder className="size-3 shrink-0 text-fg-subtle" aria-hidden="true" />
          )}
          <span className="truncate font-medium text-fg">{project.Name}</span>
          <span className="shrink-0 text-fg-ghost">·</span>
          <span className="truncate num">
            {revision === null ? "尚未锁定版本" : project.IsGitRepo ? `${revision.GitBranch ?? "游离 HEAD"}@${commit || "无提交"}` : "普通文件夹"}
          </span>
          <span className="hidden shrink-0 text-fg-ghost lg:inline">·</span>
          {revision !== null && <CircleCheck className="hidden size-3 shrink-0 text-ok lg:inline" aria-hidden="true" />}
          <span className="hidden num lg:inline">已浏览 {fileCount} 个文件</span>
        </Pill>
      ) : (
        <span className="truncate text-xs text-fg-faint">未打开项目</span>
      )}

      <span className="flex-1" />

      <button
        type="button"
        onClick={() => setCommandOpen(true)}
        aria-label="打开命令面板"
        title="搜索命令、项目、色板或文件（Ctrl+K）"
        className="no-drag hidden h-7 items-center gap-2 rounded-full border border-line bg-pill px-2.5 text-[11.5px] text-fg-subtle transition-colors hover:border-line-strong hover:bg-hover hover:text-fg md:inline-flex"
      >
        <Search className="size-3 text-fg-faint" aria-hidden="true" />
        <span>命令面板</span>
        <Kbd>Ctrl+K</Kbd>
      </button>

      <button
        type="button"
        onClick={() => setTerminalOpen(true)}
        title={containerBadge.hint}
        className="no-drag hidden xl:inline-flex"
      >
        <Pill className={containerBadge.ready ? "border-ok/30 bg-ok-soft text-ok" : ""}>
          {containerBadge.ready ? (
            <CircleCheck className="size-3 shrink-0" aria-hidden="true" />
          ) : (
            <Info className="size-3 shrink-0 text-fg-faint" aria-hidden="true" />
          )}
          {containerBadge.label}
        </Pill>
      </button>

      <div className="flex items-center gap-0.5">{actions}</div>
      <WindowControls />
    </header>
  );
}
