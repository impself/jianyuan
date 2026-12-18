import { useEffect } from "react";
import type { ComponentType } from "react";
import { Code2, FolderOpen, ListChecks, PanelRight, RefreshCw, Settings, ShieldAlert, Square, X } from "lucide-react";

import { PaneHeader, Sidebar } from "./components/Chrome";
import { Banner, Button, join } from "./components/ui";
import { ChatPanel } from "./components/ChatPanel";
import { WorkPane } from "./components/WorkPane";
import { useLayoutStore } from "./stores/useLayoutStore";
import type { Mode, NavKey } from "./stores/useWorkspaceStore";
import { useWorkspaceStore } from "./stores/useWorkspaceStore";
import { AuditView } from "./views/AuditView";
import { ProjectsView } from "./views/ProjectsView";
import { SettingsView } from "./views/SettingsView";
import { TasksView } from "./views/TasksView";

type Glyph = ComponentType<{ className?: string }>;

/** 每个页面在标题行里的名字与图标；当前项目与它锁定的版本由标题行自己显示。 */
const pageMeta: Record<NavKey, { icon: Glyph; title: string }> = {
  projects: { icon: FolderOpen, title: "项目" },
  coding: { icon: Code2, title: "编码" },
  audit: { icon: ShieldAlert, title: "审计" },
  tasks: { icon: ListChecks, title: "任务" },
  settings: { icon: Settings, title: "设置" },
};

export default function App() {
  const ready = useWorkspaceStore((store) => store.ready);
  const init = useWorkspaceStore((store) => store.init);
  const flushAllDrafts = useWorkspaceStore((store) => store.flushAllDrafts);
  const dismissError = useWorkspaceStore((store) => store.dismissError);
  const nav = useWorkspaceStore((store) => store.nav);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const error = useWorkspaceStore((store) => store.error);
  const project = useWorkspaceStore((store) => store.project);
  const openFolder = useWorkspaceStore((store) => store.openFolder);
  const refreshRevision = useWorkspaceStore((store) => store.refreshRevision);
  const busy = useWorkspaceStore((store) => store.busy);
  const cancel = useWorkspaceStore((store) => store.cancel);
  const running = useWorkspaceStore((store) => (nav === "audit" ? store.modes.audit : store.modes.coding).activeTaskID !== null);
  const workOpen = useLayoutStore((store) => store.workOpen && store.wide);
  const wide = useLayoutStore((store) => store.wide);
  const setWorkOpen = useLayoutStore((store) => store.setWorkOpen);

  useEffect(() => {
    void init();
  }, [init]);

  // 关窗前来不及等防抖定时器，先把两个模式的草稿写回去。
  useEffect(() => {
    const flush = (): void => {
      void flushAllDrafts();
    };
    window.addEventListener("pagehide", flush);
    window.addEventListener("beforeunload", flush);
    return () => {
      window.removeEventListener("pagehide", flush);
      window.removeEventListener("beforeunload", flush);
    };
  }, [flushAllDrafts]);

  // Ctrl+O 打开项目，和侧边栏里标出的快捷键一致。
  useEffect(() => {
    const onkeydown = (event: KeyboardEvent): void => {
      if (event.ctrlKey && !event.shiftKey && !event.altKey && event.key.toLowerCase() === "o") {
        event.preventDefault();
        void openFolder();
      }
    };
    window.addEventListener("keydown", onkeydown);
    return () => window.removeEventListener("keydown", onkeydown);
  }, [openFolder]);

  const inChat = nav === "coding" || nav === "audit";
  const mode: Mode = nav === "audit" ? "audit" : "coding";

  return (
    <div className="@container flex h-full bg-base text-fg">
      <Sidebar />
      <main className="flex min-w-0 flex-1 flex-col">
        <PaneHeader
          icon={pageMeta[nav].icon}
          title={pageMeta[nav].title}
          actions={
            inChat ? (
              <>
                {running && (
                  <Button variant="warn" size="icon" className="rounded-md" aria-label="停止" title="停止回答" onClick={() => void cancel(mode)}>
                    <Square className="size-3 fill-current" aria-hidden="true" />
                  </Button>
                )}
                <Button variant="ghost" size="icon" aria-label="项目详情" title="项目详情：重新扫描、读取范围" onClick={() => setNav("projects")}>
                  <FolderOpen className="size-4" aria-hidden="true" />
                </Button>
                <Button variant="ghost" size="icon" aria-label="重新扫描版本" title="重新扫描版本" disabled={project === null || busy} onClick={() => void refreshRevision()}>
                  <RefreshCw className="size-4" aria-hidden="true" />
                </Button>
                <Button
                  variant="ghost"
                  size="icon"
                  aria-label={workOpen ? "收起工作区" : "展开工作区"}
                  title={wide ? (workOpen ? "收起工作区" : "展开工作区") : "窗口太窄，工作区已收起"}
                  aria-pressed={workOpen}
                  disabled={!wide}
                  className={join(workOpen && "bg-hover text-fg")}
                  onClick={() => setWorkOpen(!workOpen)}
                >
                  <PanelRight className="size-4" aria-hidden="true" />
                </Button>
              </>
            ) : null
          }
        />
        {error !== null && (
          <div className="shrink-0 border-b border-line px-3 py-2">
            <Banner
              tone="bad"
              action={
                <Button variant="ghost" size="icon" onClick={dismissError} aria-label="关闭提示">
                  <X className="size-3.5" aria-hidden="true" />
                </Button>
              }
            >
              {error}
            </Banner>
          </div>
        )}
        <div className="flex min-h-0 flex-1">
          <div className="min-w-0 flex-1">
            {!ready ? (
              <p className="p-6 text-sm text-fg-subtle">正在启动…</p>
            ) : (
              <>
                {/* 五个页面都常驻：切换只改可见性，草稿、滚动位置与历史都不会丢。 */}
                <div hidden={nav !== "projects"} className="h-full">
                  <ProjectsView />
                </div>
                <div hidden={nav !== "coding"} className="h-full">
                  <ChatPanel mode="coding" />
                </div>
                <div hidden={nav !== "audit"} className="h-full">
                  <AuditView />
                </div>
                <div hidden={nav !== "tasks"} className="h-full">
                  <TasksView />
                </div>
                <div hidden={nav !== "settings"} className="h-full">
                  <SettingsView />
                </div>
              </>
            )}
          </div>
          <WorkPane />
        </div>
      </main>
    </div>
  );
}
