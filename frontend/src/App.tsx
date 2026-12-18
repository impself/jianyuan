import { useEffect } from "react";
import { X } from "lucide-react";

import { NavRail, StatusBar, TitleBar } from "./components/Chrome";
import { Banner, Button } from "./components/ui";
import { useWorkspaceStore } from "./stores/useWorkspaceStore";
import { AuditView } from "./views/AuditView";
import { CodingView } from "./views/CodingView";
import { ProjectsView } from "./views/ProjectsView";
import { SettingsView } from "./views/SettingsView";
import { TasksView } from "./views/TasksView";

export default function App() {
  const ready = useWorkspaceStore((store) => store.ready);
  const init = useWorkspaceStore((store) => store.init);
  const flushAllDrafts = useWorkspaceStore((store) => store.flushAllDrafts);
  const dismissError = useWorkspaceStore((store) => store.dismissError);
  const nav = useWorkspaceStore((store) => store.nav);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const error = useWorkspaceStore((store) => store.error);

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

  const mode = nav === "coding" || nav === "audit" ? nav : "neutral";

  return (
    <div data-mode={mode} className="@container flex h-full flex-col bg-ink-950 text-paper-50">
      <TitleBar />
      {error !== null && (
        <div className="shrink-0 border-b border-ink-800 bg-ink-900 px-3 py-2">
          <Banner
            tone="bad"
            action={
              <Button variant="ghost" size="icon" onClick={dismissError} aria-label="关闭提示">
                <X className="size-3.5" />
              </Button>
            }
          >
            {error}
          </Banner>
        </div>
      )}
      <div className="flex min-h-0 flex-1">
        <NavRail nav={nav} onSelect={setNav} />
        <main className="min-w-0 flex-1">
          {!ready ? (
            <p className="p-6 text-sm text-paper-500">正在启动…</p>
          ) : (
            <>
              {/* 五个面板都常驻：切换导航只改可见性，草稿、滚动位置与历史都不会丢。 */}
              <div hidden={nav !== "projects"} className="h-full">
                <ProjectsView />
              </div>
              <div hidden={nav !== "coding"} className="h-full">
                <CodingView />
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
        </main>
      </div>
      <StatusBar nav={nav} />
    </div>
  );
}
