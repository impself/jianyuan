import { useEffect, useState } from "react";
import type { ComponentType, ReactNode } from "react";
import { Events, Window } from "@wailsio/runtime";
import { motion } from "framer-motion";
import {
  AlertTriangle,
  BookOpen,
  ChevronDown,
  ChevronRight,
  CircleCheck,
  Code2,
  Copy,
  Eye,
  EyeOff,
  FileText,
  Folder,
  FolderCog,
  FolderGit2,
  FolderOpen,
  GitBranch,
  Info,
  ListChecks,
  Loader2,
  MessageSquarePlus,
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
import { CoreSwitch } from "../fx/CoreSwitch";
import { DynamicIsland } from "../fx/DynamicIsland";
import type { IslandTask } from "../fx/DynamicIsland";
import { Metal } from "../fx/Metal";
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
  "relative flex h-8 w-full items-center gap-2 rounded-[8px] px-2.5 text-left text-[13px] transition-colors duration-150 motion-reduce:transition-none";

interface RowProps {
  navKey?: NavKey;
  active?: boolean;
  pillId?: string;
  onClick: () => void;
  disabled?: boolean;
  title?: string;
  className?: string;
  children: ReactNode;
}

function Row({ navKey, active = false, pillId, onClick, disabled, title, className, children }: RowProps) {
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
        className,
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
      <span className="relative z-10 flex w-full min-w-0 items-center gap-2">{children}</span>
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

/**
 * Sidebar 左侧导航栏（以项目为主导）：
 * 当前打开的项目展开出「编码工作台 / 安全审计 / 项目简介」子入口，两种模式明确服务于所属项目；
 * 全站共用同一枚 layoutId="sidebar-nav-pill" 选中胶囊，杜绝父子同时泛灰高亮的视觉割裂。
 */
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
  const newSession = useWorkspaceStore((store) => store.newSession);
  const selectSession = useWorkspaceStore((store) => store.selectSession);

  const setSidebarOpen = useLayoutStore((store) => store.setSidebarOpen);
  const resolvedTheme = useLayoutStore((store) => store.resolvedTheme);
  const setTheme = useLayoutStore((store) => store.setTheme);
  const privacyMode = useLayoutStore((store) => store.privacyMode);
  const togglePrivacyMode = useLayoutStore((store) => store.togglePrivacyMode);

  const activeTasks =
    coding.sessions.filter((s) => s.running).length + audit.sessions.filter((s) => s.running).length ||
    (coding.activeTaskID !== null ? 1 : 0) + (audit.activeTaskID !== null ? 1 : 0);
  const erroredTasks = (coding.error !== null ? 1 : 0) + (audit.error !== null ? 1 : 0);

  const projectModeRow = (mode: Mode, label: string, state: typeof coding): ReactNode => {
    const Icon = modeIcon[mode];
    const isRunning = state.activeTaskID !== null || state.sessions.some((s) => s.running);
    const hasError = state.error !== null;
    const isActive = nav === mode;
    return (
      <div className="space-y-0.5">
        <div className="flex items-center gap-0.5">
          <div className="min-w-0 flex-1">
            <Row
              navKey={mode}
              active={isActive}
              pillId="sidebar-nav-pill"
              className="h-8.5 px-2.5 text-[13px]"
              onClick={() => setNav(mode)}
            >
              <Icon className={join("size-3.5 shrink-0", isActive ? "text-accent" : "text-fg-faint")} aria-hidden="true" />
              <span className="flex-1 truncate">{label}</span>
              {isRunning ? (
                <Loader2 className="size-3 shrink-0 animate-spin text-accent motion-reduce:animate-none" aria-label="运行中" />
              ) : hasError ? (
                <AlertTriangle className="size-3 shrink-0 text-bad" aria-label="存在异常" />
              ) : (
                <span className="num text-[10.5px] text-fg-ghost">{state.sessions.length || state.turns.length}</span>
              )}
            </Row>
          </div>
          <button
            type="button"
            disabled={busy}
            aria-label={mode === "coding" ? "新建编码会话" : "新建审计会话"}
            title="新建独立会话"
            onClick={() => void newSession(mode)}
            className="flex size-6 shrink-0 items-center justify-center rounded-[6px] text-fg-ghost transition-colors hover:bg-pill hover:text-fg disabled:opacity-40"
          >
            <MessageSquarePlus className="size-3" aria-hidden="true" />
          </button>
        </div>
        {isActive && state.sessions.length > 0 && (
          <div className="ml-3 space-y-0.5 border-l border-line pl-1.5" role="list" aria-label={`${label}会话列表`}>
            {state.sessions.map((session) => {
              const selected = session.session_id === state.sessionID;
              const title = session.title || "新对话";
              return (
                <button
                  key={session.session_id}
                  type="button"
                  role="listitem"
                  title={title}
                  onClick={() => void selectSession(mode, session.session_id)}
                  className={join(
                    "flex h-6 w-full items-center gap-1.5 rounded-[6px] px-2 text-left text-[11px] transition-colors",
                    selected ? "bg-accent-soft font-medium text-accent" : "text-fg-subtle hover:bg-pill hover:text-fg",
                  )}
                >
                  {session.running && (
                    <Loader2 className="size-2.5 shrink-0 animate-spin text-accent motion-reduce:animate-none" aria-label="运行中" />
                  )}
                  <span className="min-w-0 flex-1 truncate">{title}</span>
                  <span className="num shrink-0 text-[10px] text-fg-ghost">{session.turn_count}</span>
                </button>
              );
            })}
          </div>
        )}
      </div>
    );
  };

  return (
    <aside aria-label="侧边栏" className="no-drag flex h-full flex-col bg-side">
      <div className="drag-region flex h-[44px] shrink-0 items-center gap-2.5 px-3.5">
        <Metal variant="circle" accent className="shrink-0">
          <span
            className="flex size-5.5 items-center justify-center rounded-[6px] bg-accent text-[11px] leading-none font-bold text-accent-fg shadow-[0_0_12px_-2px_var(--prism-accent)]"
            aria-hidden="true"
          >
            鉴
          </span>
        </Metal>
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

      <div className="space-y-1 px-2.5 pt-2 pb-1">
        <Row className="h-8.5" onClick={() => void openFolder()} disabled={busy} title="打开本地文件夹或 Git 仓库（Ctrl+O）">
          <FolderOpen className="size-4 shrink-0 text-fg-faint" aria-hidden="true" />
          <span className="flex-1">打开项目</span>
          <Kbd>Ctrl+O</Kbd>
        </Row>
        <Row className="h-8.5" navKey="tasks" active={nav === "tasks"} pillId="sidebar-nav-pill" onClick={() => setNav("tasks")}>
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

      <nav aria-label="主导航" className="no-drag min-h-0 flex-1 overflow-y-auto px-2.5 py-2">
        <Section
          title="当前工作区"
          actions={
            <Button
              variant="ghost"
              size="icon"
              aria-label="项目管理"
              title="项目简介、重新扫描与读取范围"
              className="size-6 rounded-[6px]"
              onClick={() => setNav("projects")}
            >
              <FolderCog className="size-3.5" aria-hidden="true" />
            </Button>
          }
        />

        <div className="space-y-1.5">
          {recent.length === 0 ? (
            <p className="px-2.5 py-3 text-xs leading-5 text-fg-ghost">
              尚未打开项目。点击上方「打开项目」后，编码与审计工作台将显示在这里。
            </p>
          ) : (
            recent.map((item) => {
              const ItemIcon = item.IsGitRepo ? FolderGit2 : Folder;
              const isCurrent = item.ProjectID === project?.ProjectID;
              const displayPath = redactPath(item.RootPath, privacyMode);

              if (!isCurrent) {
                return (
                  <Row
                    key={item.ProjectID}
                    className="h-8.5"
                    disabled={busy}
                    title={`切换到 ${displayPath}`}
                    onClick={() => void openPath(item.RootPath)}
                  >
                    <ChevronRight className="size-3 shrink-0 text-fg-ghost" aria-hidden="true" />
                    <ItemIcon className="size-3.5 shrink-0 text-fg-faint" aria-hidden="true" />
                    <span className="min-w-0 flex-1 truncate">{item.Name}</span>
                    <span className="num shrink-0 text-[10px] text-fg-ghost">{relativeTime(item.UpdatedAt)}</span>
                  </Row>
                );
              }

              return (
                <div key={item.ProjectID} className="space-y-1.5">
                  <button
                    type="button"
                    disabled={busy}
                    title={`${displayPath}（当前项目）`}
                    onClick={() => setNav("projects")}
                    className="flex h-9 w-full items-center gap-2 rounded-[8px] px-2.5 text-left text-[13px] font-semibold text-fg transition-colors hover:bg-pill"
                  >
                    <ChevronDown className="size-3 shrink-0 text-fg-faint" aria-hidden="true" />
                    <ItemIcon className="size-4 shrink-0 text-accent" aria-hidden="true" />
                    <span className="min-w-0 flex-1 truncate">{item.Name}</span>
                    <span className="num shrink-0 text-[10px] font-normal text-fg-ghost">
                      {relativeTime(item.UpdatedAt)}
                    </span>
                  </button>

                  {/* 服务于当前项目的子入口：宽松间距 + 清晰左轨 */}
                  <div
                    role="group"
                    aria-label={`${item.Name} 的工作台`}
                    className="ml-3.5 space-y-1 border-l border-line-strong pl-2.5"
                  >
                    {projectModeRow("coding", "编码工作台", coding)}
                    {projectModeRow("audit", "安全审计", audit)}
                    <Row
                      navKey="projects"
                      active={nav === "projects"}
                      pillId="sidebar-nav-pill"
                      className="h-8.5 px-2.5 text-[13px]"
                      onClick={() => setNav("projects")}
                    >
                      <FileText
                        className={join("size-3.5 shrink-0", nav === "projects" ? "text-accent" : "text-fg-faint")}
                        aria-hidden="true"
                      />
                      <span className="flex-1 truncate">项目简介</span>
                    </Row>
                  </div>
                </div>
              );
            })
          )}
        </div>
      </nav>

      {/* 底部固定工具与设置分组：自然填补左下空白，同时将「知识与 Skill」与「设置」明确分离 */}
      <div className="no-drag shrink-0 space-y-1 border-t border-line px-2.5 py-2.5">
        <Row
          className="h-8.5"
          navKey="extensions"
          active={nav === "extensions"}
          pillId="sidebar-nav-pill"
          onClick={() => setNav("extensions")}
          title="L2–L4 知识库、SKILL.md 只读校验与容器 Semgrep 扫描"
        >
          <BookOpen className={join("size-4 shrink-0", nav === "extensions" ? "text-accent" : "text-fg-faint")} aria-hidden="true" />
          <span className="flex-1 truncate">知识与 Skill</span>
        </Row>
        <Row
          className="h-8.5"
          navKey="settings"
          active={nav === "settings"}
          pillId="sidebar-nav-pill"
          data-nav="settings"
          aria-current={nav === "settings" ? "page" : undefined}
          onClick={() => setNav("settings")}
          title="外观主题、模型配置、真实用量与交付门禁"
        >
          <Settings className={join("size-4 shrink-0", nav === "settings" ? "text-accent" : "text-fg-faint")} aria-hidden="true" />
          <span className="flex-1 truncate">设置</span>
        </Row>
      </div>

      <div className="flex h-10 shrink-0 items-center gap-1 border-t border-line px-2.5">
        <Button
          variant="ghost"
          size="small"
          className="h-7 flex-1 justify-center gap-1.5 rounded-[7px] px-2 text-xs text-fg-subtle"
          aria-label="切换明暗主题"
          title={resolvedTheme === "dark" ? "切换为浅色主题" : "切换为深色主题"}
          onClick={() => setTheme(resolvedTheme === "dark" ? "light" : "dark")}
        >
          {resolvedTheme === "dark" ? <Sun className="size-3.5" aria-hidden="true" /> : <Moon className="size-3.5" aria-hidden="true" />}
          <span>{resolvedTheme === "dark" ? "浅色" : "深色"}</span>
        </Button>
        <Button
          variant="ghost"
          size="small"
          className={join("h-7 flex-1 justify-center gap-1.5 rounded-[7px] px-2 text-xs", privacyMode ? "bg-warn-soft text-warn" : "text-fg-subtle")}
          aria-label={privacyMode ? "关闭隐私脱敏" : "开启隐私脱敏"}
          aria-pressed={privacyMode}
          title="隐私脱敏（Ctrl+Shift+P）"
          onClick={togglePrivacyMode}
        >
          {privacyMode ? <EyeOff className="size-3.5" aria-hidden="true" /> : <Eye className="size-3.5" aria-hidden="true" />}
          <span>脱敏</span>
        </Button>
      </div>
    </aside>
  );
}

interface PaneHeaderProps {
  icon: ComponentType<{ className?: string }>;
  title: ReactNode;
  actions?: ReactNode;
  showWindowControls?: boolean;
}

/**
 * PaneHeader 顶部上下文条（项目主导面包屑）：
 * `[项目名 · 分支@提交]` 在前，若处于编码/审计页，提供零开销的「编码 | 审计」项目内分段切换胶囊。
 */
export function PaneHeader({ icon: Icon, title, actions, showWindowControls = true }: PaneHeaderProps) {
  const nav = useWorkspaceStore((store) => store.nav);
  const setNav = useWorkspaceStore((store) => store.setNav);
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
  const inProjectMode = nav === "coding" || nav === "audit";
  const runningMode = useWorkspaceStore((store) =>
    store.modes.audit.activeTaskID !== null ? "audit" : store.modes.coding.activeTaskID !== null ? "coding" : null,
  );
  const islandTasks: IslandTask[] =
    runningMode === null
      ? []
      : [
          {
            id: runningMode,
            title: runningMode === "audit" ? "审计流水线运行中" : "编码会话生成中",
            detail: runningMode === "audit" ? "六阶段推进中" : "正在流式输出",
          },
        ];

  return (
    <header
      aria-label="工作区标题栏"
      className="drag-region @container flex h-[44px] shrink-0 items-center gap-2 border-b border-line bg-base/80 pl-3 backdrop-blur-md"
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

      {/* 项目上下文前置 */}
      {busy ? (
        <Pill>
          <Spinner />
          正在更新清单…
        </Pill>
      ) : project !== null && revision !== null ? (
        <button
          type="button"
          onClick={() => setNav("projects")}
          title={project.IsGitRepo ? "点击查看项目概览与读取范围" : "当前项目不是 Git 仓库"}
          className="no-drag inline-flex h-6 max-w-[360px] min-w-0 items-center gap-1.5 rounded-full border border-line bg-pill px-2.5 text-xs text-fg-subtle transition-colors hover:border-line-strong hover:text-fg"
        >
          {project.IsGitRepo ? (
            <GitBranch className="size-3 shrink-0 text-accent" aria-hidden="true" />
          ) : (
            <Folder className="size-3 shrink-0 text-fg-subtle" aria-hidden="true" />
          )}
          <span className="truncate font-semibold text-fg">{project.Name}</span>
          <span className="shrink-0 text-fg-ghost">·</span>
          <span className="truncate num">
            {project.IsGitRepo ? `${revision.GitBranch ?? "游离 HEAD"}@${commit || "无提交"}` : "普通文件夹"}
          </span>
          <span className="hidden shrink-0 text-fg-ghost @4xl:inline">·</span>
          <CircleCheck className="hidden size-3 shrink-0 text-ok @4xl:inline" aria-hidden="true" />
          <span className="hidden num @4xl:inline">{fileCount} 文件</span>
        </button>
      ) : project !== null ? (
        <button
          type="button"
          onClick={() => setNav("projects")}
          title="尚未锁定版本快照，点击前往项目概览锁定"
          className="no-drag inline-flex h-6 max-w-[360px] min-w-0 items-center gap-1.5 rounded-full border border-warn/35 bg-warn-soft px-2.5 text-xs text-fg-subtle transition-colors hover:border-line-strong hover:text-fg"
        >
          <Folder className="size-3 shrink-0 text-warn" aria-hidden="true" />
          <span className="truncate font-semibold text-fg">{project.Name}</span>
          <span className="shrink-0 text-fg-ghost">·</span>
          <span className="shrink-0 text-warn">尚未锁定版本</span>
        </button>
      ) : (
        <span className="truncate text-xs text-fg-faint">未打开项目</span>
      )}

      <ChevronRight className="size-3.5 shrink-0 text-fg-ghost" aria-hidden="true" />

      {/* 在编码/审计工作台内提供项目级零开销分段切换 */}
      {inProjectMode && project !== null ? (
        <CoreSwitch />
      ) : (
        <span className="flex shrink-0 items-center gap-1.5 text-[13px] font-semibold text-fg">
          <Icon className="size-3.5 shrink-0 text-accent" aria-hidden="true" />
          {title}
        </span>
      )}

      {/* 灵动岛放在文档流里居中；不设 min-w-0，宽度不够时让项目胶囊先截断，而不是把岛压扁压到邻居身上 */}
      <div className="flex flex-1 items-center justify-center">
        <DynamicIsland tasks={islandTasks} />
      </div>

      <button
        type="button"
        onClick={() => setCommandOpen(true)}
        aria-label="打开命令面板"
        title="搜索命令、项目、色板或文件（Ctrl+K）"
        className="no-drag hidden shrink-0 items-center gap-2 rounded-full border border-line bg-pill px-2.5 text-[11.5px] whitespace-nowrap text-fg-subtle transition-colors hover:border-line-strong hover:bg-hover hover:text-fg @2xl:inline-flex"
      >
        <Search className="size-3 text-fg-faint" aria-hidden="true" />
        <span className="hidden @3xl:inline">命令面板</span>
        <Kbd>Ctrl+K</Kbd>
      </button>

      <button
        type="button"
        onClick={() => setTerminalOpen(true)}
        title={containerBadge.hint}
        className="no-drag hidden shrink-0 whitespace-nowrap @2xl:inline-flex"
      >
        <Pill className={containerBadge.ready ? "border-ok/30 bg-ok-soft text-ok" : ""}>
          {containerBadge.ready ? (
            <CircleCheck className="size-3 shrink-0" aria-hidden="true" />
          ) : (
            <Info className="size-3 shrink-0 text-fg-faint" aria-hidden="true" />
          )}
          <span className="hidden @3xl:inline">{containerBadge.label}</span>
          <span className="@3xl:hidden">{containerBadge.short}</span>
        </Pill>
      </button>

      <div className={join("flex items-center gap-0.5", !showWindowControls && "pr-2")}>{actions}</div>
      {showWindowControls && <WindowControls />}
    </header>
  );
}
