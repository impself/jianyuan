import { Suspense, lazy, useEffect, useMemo } from "react";
import type { ComponentType } from "react";
import { AnimatePresence, MotionConfig, motion } from "framer-motion";
import { Code2, FolderOpen, ListChecks, PanelRight, RefreshCw, Settings, ShieldAlert, Square, X } from "lucide-react";
import { Tooltip } from "radix-ui";
import { Group, Panel, Separator } from "react-resizable-panels";
import { Toaster } from "sonner";

import { ChatPanel } from "./components/ChatPanel";
import { PaneHeader, Sidebar } from "./components/Chrome";
import { CommandPalette } from "./components/CommandPalette";
import { ErrorBoundary } from "./components/ErrorBoundary";
import { WorkbenchSkeleton } from "./components/Skeleton";
import { StatusBar } from "./components/StatusBar";
import { Banner, Button, Spinner, join } from "./components/ui";
import { WorkPane } from "./components/WorkPane";

const TerminalDrawer = lazy(() =>
  import("./components/TerminalDrawer").then((mod) => ({ default: mod.TerminalDrawer })),
);
import { applyCoreDOM, sidebarBounds, useLayoutStore, workBounds } from "./stores/useLayoutStore";
import type { Mode, NavKey } from "./stores/useWorkspaceStore";
import { useWorkspaceStore } from "./stores/useWorkspaceStore";
import { AuditView } from "./views/AuditView";
import { ProjectsView } from "./views/ProjectsView";
import { SettingsView } from "./views/SettingsView";
import { TasksView } from "./views/TasksView";

type Glyph = ComponentType<{ className?: string }>;

const pageMeta: Record<NavKey, { icon: Glyph; title: string }> = {
  projects: { icon: FolderOpen, title: "项目" },
  coding: { icon: Code2, title: "编码" },
  audit: { icon: ShieldAlert, title: "审计" },
  tasks: { icon: ListChecks, title: "任务" },
  settings: { icon: Settings, title: "设置" },
};

const separatorClass =
  "no-drag relative z-20 w-px shrink-0 cursor-col-resize bg-line outline-none transition-colors hover:bg-accent focus-visible:bg-accent data-[separator=active]:bg-accent after:absolute after:inset-y-0 after:-inset-x-1 after:content-['']";

export default function App() {
  const ready = useWorkspaceStore((store) => store.ready);
  const init = useWorkspaceStore((store) => store.init);
  const dismissError = useWorkspaceStore((store) => store.dismissError);
  const nav = useWorkspaceStore((store) => store.nav);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const error = useWorkspaceStore((store) => store.error);
  const project = useWorkspaceStore((store) => store.project);
  const openFolder = useWorkspaceStore((store) => store.openFolder);
  const refreshRevision = useWorkspaceStore((store) => store.refreshRevision);
  const busy = useWorkspaceStore((store) => store.busy);
  const cancel = useWorkspaceStore((store) => store.cancel);
  const running = useWorkspaceStore(
    (store) => (nav === "audit" ? store.modes.audit : store.modes.coding).activeTaskID !== null,
  );

  const resolvedTheme = useLayoutStore((store) => store.resolvedTheme);
  const sidebarOpen = useLayoutStore((store) => store.sidebarOpen);
  const setSidebarOpen = useLayoutStore((store) => store.setSidebarOpen);
  const setSidebarWidth = useLayoutStore((store) => store.setSidebarWidth);
  const workOpen = useLayoutStore((store) => store.workOpen && store.wide);
  const wide = useLayoutStore((store) => store.wide);
  const setWorkOpen = useLayoutStore((store) => store.setWorkOpen);
  const setWorkWidth = useLayoutStore((store) => store.setWorkWidth);
  const setCommandOpen = useLayoutStore((store) => store.setCommandOpen);
  const terminalOpen = useLayoutStore((store) => store.terminalOpen);
  const setTerminalOpen = useLayoutStore((store) => store.setTerminalOpen);
  const togglePrivacyMode = useLayoutStore((store) => store.togglePrivacyMode);

  // 仅在挂载、重开或切换项目时读取初始宽度：react-resizable-panels 将 defaultSize 作为 Panel 注册依赖，
  // 拖动期间若直接订阅 store 宽度，首帧更新就会重建 axis 并中断后续 pointermove。
  const inspectorKey = project?.ProjectID ?? "no-project";
  const sidebarDefaultWidth = useMemo(
    () => (sidebarOpen ? useLayoutStore.getState().sidebarWidth : sidebarBounds.default),
    [sidebarOpen],
  );
  const workDefaultWidth = useMemo(() => {
    if (!workOpen) return workBounds.default;
    const layout = useLayoutStore.getState();
    const raw = layout.projectWorkWidths[inspectorKey] ?? layout.workWidth;
    return Math.min(workBounds.max, Math.max(workBounds.min, Math.round(raw)));
  }, [inspectorKey, workOpen]);

  useEffect(() => {
    void init();
  }, [init]);

  // 双核身份色跟随导航：进入审计即整站切换为琥珀朱砂光轨，其余为冰青钴蓝。
  const core = nav === "audit" ? "hunt" : "build";
  useEffect(() => {
    applyCoreDOM(core);
  }, [core]);

  useEffect(() => {
    const onkeydown = (event: KeyboardEvent): void => {
      const mod = event.ctrlKey || event.metaKey;
      if (!mod || event.altKey) return;
      const key = event.key.toLowerCase();

      if (!event.shiftKey && key === "k") {
        event.preventDefault();
        setCommandOpen(!useLayoutStore.getState().commandOpen);
      } else if (!event.shiftKey && key === "o") {
        event.preventDefault();
        void openFolder();
      } else if (!event.shiftKey && key === "b") {
        event.preventDefault();
        setSidebarOpen(!useLayoutStore.getState().sidebarOpen);
      } else if (!event.shiftKey && key === "j") {
        event.preventDefault();
        setWorkOpen(!useLayoutStore.getState().workOpen);
      } else if (!event.shiftKey && event.key === "`") {
        event.preventDefault();
        setTerminalOpen(!useLayoutStore.getState().terminalOpen);
      } else if (event.shiftKey && key === "p") {
        event.preventDefault();
        togglePrivacyMode();
      } else if (!event.shiftKey && key === "l") {
        const currentNav = useWorkspaceStore.getState().nav;
        if (currentNav === "coding" || currentNav === "audit") {
          event.preventDefault();
          const target = document.querySelector<HTMLTextAreaElement>(`textarea[data-console-mode="${currentNav}"]`);
          target?.focus();
        }
      }
    };
    window.addEventListener("keydown", onkeydown);
    return () => window.removeEventListener("keydown", onkeydown);
  }, [openFolder, setCommandOpen, setSidebarOpen, setTerminalOpen, setWorkOpen, togglePrivacyMode]);

  const inChat = nav === "coding" || nav === "audit";
  const mode: Mode = nav === "audit" ? "audit" : "coding";

  return (
    <MotionConfig reducedMotion="user">
      <Tooltip.Provider delayDuration={350}>
        <div className="relative flex h-full flex-col bg-base text-fg">
          {/* 流动棱镜极光脊线（极低速呼吸） */}
          <div aria-hidden="true" className="prism-rim-line pointer-events-none h-[2px] shrink-0 opacity-80" />

          {/* 双核换肤扫场：切换编码/审计时，一整片内核色光晕从中心荡开再隐去 */}
          <AnimatePresence>
            <motion.div
              key={core}
              aria-hidden="true"
              initial={{ opacity: 0.6 }}
              animate={{ opacity: 0 }}
              exit={{ opacity: 0 }}
              transition={{ duration: 0.95, ease: [0.22, 1, 0.36, 1] }}
              className="pointer-events-none fixed inset-0 z-30"
              style={{
                background:
                  "radial-gradient(62% 62% at 50% 38%, rgba(var(--core-rgb), 0.3), transparent 72%)",
              }}
            />
          </AnimatePresence>

          <div className="min-h-0 flex-1 overflow-hidden">
            <Group orientation="horizontal" className="h-full w-full">
              {sidebarOpen && (
                <>
                  <Panel
                    id="sidebar"
                    defaultSize={sidebarDefaultWidth}
                    minSize={sidebarBounds.min}
                    maxSize={sidebarBounds.max}
                    onResize={(size) => {
                      if (size.inPixels >= sidebarBounds.min) {
                        setSidebarWidth(size.inPixels);
                      }
                    }}
                  >
                    <Sidebar />
                  </Panel>
                  <Separator id="sidebar-sep" aria-label="调整左侧导航栏宽度" className={separatorClass} />
                </>
              )}

              <Panel id="main" minSize={420} className="prism-canvas-bg prism-grain flex min-w-0 flex-col">
                <main className="flex h-full min-w-0 flex-1 flex-col">
                  <PaneHeader
                    icon={pageMeta[nav].icon}
                    title={pageMeta[nav].title}
                    showWindowControls={!workOpen}
                    actions={
                      inChat ? (
                        <>
                          {running && (
                            <Button
                              variant="warn"
                              size="icon"
                              className="size-7 rounded-[7px]"
                              aria-label="停止"
                              title="停止回答"
                              onClick={() => void cancel(mode)}
                            >
                              <Square className="size-2.5 fill-current" aria-hidden="true" />
                            </Button>
                          )}
                          <Button
                            variant="ghost"
                            size="icon"
                            className="size-7 rounded-[7px]"
                            aria-label="项目详情"
                            title="项目详情：重新扫描、读取范围"
                            onClick={() => setNav("projects")}
                          >
                            <FolderOpen className="size-3.5" aria-hidden="true" />
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon"
                            className="size-7 rounded-[7px]"
                            aria-label="重新扫描版本"
                            title="重新扫描版本"
                            disabled={project === null || busy}
                            onClick={() => void refreshRevision()}
                          >
                            <RefreshCw className="size-3.5" aria-hidden="true" />
                          </Button>
                          <Button
                            variant="ghost"
                            size="icon"
                            className={join("size-7 rounded-[7px]", workOpen && "bg-accent-soft text-accent")}
                            aria-label={workOpen ? "收起检查器" : "展开检查器"}
                            title={wide ? (workOpen ? "收起检查器（Ctrl+J）" : "展开检查器（Ctrl+J）") : "窗口太窄，检查器已自动收起"}
                            aria-pressed={workOpen}
                            disabled={!wide}
                            onClick={() => setWorkOpen(!workOpen)}
                          >
                            <PanelRight className="size-3.5" aria-hidden="true" />
                          </Button>
                        </>
                      ) : null
                    }
                  />

                  {error !== null && (
                    <div className="shrink-0 px-4 pt-2.5">
                      <Banner
                        tone="bad"
                        action={
                          <Button variant="ghost" size="icon" className="size-6" onClick={dismissError} aria-label="关闭提示">
                            <X className="size-3.5" aria-hidden="true" />
                          </Button>
                        }
                      >
                        {error}
                      </Banner>
                    </div>
                  )}

                  <div className="min-h-0 flex-1 overflow-hidden">
                    {!ready ? (
                      <WorkbenchSkeleton />
                    ) : (
                      <>
                        <div hidden={nav !== "projects"} className="h-full">
                          <ErrorBoundary scope="项目视图" compact>
                            <ProjectsView />
                          </ErrorBoundary>
                        </div>
                        <div hidden={nav !== "coding"} className="h-full">
                          <ErrorBoundary scope="编码工作台" compact>
                            <ChatPanel mode="coding" />
                          </ErrorBoundary>
                        </div>
                        <div hidden={nav !== "audit"} className="h-full">
                          <ErrorBoundary scope="审计工作台" compact>
                            <AuditView key={project?.ProjectID ?? "none"} />
                          </ErrorBoundary>
                        </div>
                        <div hidden={nav !== "tasks"} className="h-full">
                          <ErrorBoundary scope="任务队列" compact>
                            <TasksView />
                          </ErrorBoundary>
                        </div>
                        <div hidden={nav !== "settings"} className="h-full">
                          <ErrorBoundary scope="设置" compact>
                            <SettingsView />
                          </ErrorBoundary>
                        </div>
                      </>
                    )}
                  </div>
                </main>
              </Panel>

              {workOpen && (
                <>
                  <Separator id="inspector-sep" aria-label="调整右侧检查器宽度" className={separatorClass} />
                  <Panel
                    id="inspector"
                    key={inspectorKey}
                    defaultSize={workDefaultWidth}
                    minSize={workBounds.min}
                    maxSize={workBounds.max}
                    onResize={(size) => {
                      if (size.inPixels >= workBounds.min) {
                        setWorkWidth(size.inPixels);
                      }
                    }}
                  >
                    <ErrorBoundary scope="右侧检查器" compact>
                      <WorkPane />
                    </ErrorBoundary>
                  </Panel>
                </>
              )}
            </Group>
          </div>

          {terminalOpen && (
            <Suspense
              fallback={
                <div className="flex h-[240px] shrink-0 items-center justify-center gap-2 border-t border-line bg-side text-xs text-fg-ghost">
                  <Spinner className="size-3.5" />
                  <span>加载容器终端…</span>
                </div>
              }
            >
              <TerminalDrawer />
            </Suspense>
          )}
          <StatusBar />
          <CommandPalette />
          <Toaster
            theme={resolvedTheme}
            position="top-right"
            offset={52}
            toastOptions={{
              className: "!rounded-[10px] !border !border-line-strong !bg-raise/95 !text-fg !backdrop-blur-xl !shadow-[var(--prism-shadow-popover)]",
            }}
          />
        </div>
      </Tooltip.Provider>
    </MotionConfig>
  );
}
