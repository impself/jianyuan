import { Command } from "cmdk";
import { Dialog } from "radix-ui";
import {
  BookOpen,
  Code2,
  Eye,
  EyeOff,
  FileCode,
  FolderGit2,
  FolderOpen,
  ListChecks,
  Moon,
  PanelLeft,
  PanelRight,
  RefreshCw,
  Search,
  Settings,
  ShieldAlert,
  Sun,
  Terminal,
} from "lucide-react";

import { redactPath } from "../lib/redact";
import { Beam } from "../fx/Beam";
import { schemeMeta, useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Kbd } from "./ui";

const maxPaletteFiles = 40;

const itemClass =
  "flex cursor-pointer items-center gap-2.5 rounded-[8px] px-2.5 py-2 text-[13px] text-fg-subtle outline-none select-none transition-colors aria-disabled:cursor-not-allowed aria-disabled:opacity-40";

/**
 * CommandPalette 基于 Radix UI Dialog + cmdk（对齐 shadcn/ui CommandDialog 官方模式）。
 * 支持 Ctrl+K / ⌘K 唤起，零手搓焦点陷阱与模糊检索逻辑。
 */
export function CommandPalette() {
  const open = useLayoutStore((store) => store.commandOpen);
  const setOpen = useLayoutStore((store) => store.setCommandOpen);
  const sidebarOpen = useLayoutStore((store) => store.sidebarOpen);
  const setSidebarOpen = useLayoutStore((store) => store.setSidebarOpen);
  const workOpen = useLayoutStore((store) => store.workOpen);
  const setWorkOpen = useLayoutStore((store) => store.setWorkOpen);
  const terminalOpen = useLayoutStore((store) => store.terminalOpen);
  const setTerminalOpen = useLayoutStore((store) => store.setTerminalOpen);
  const openFile = useLayoutStore((store) => store.openFile);
  const resolvedTheme = useLayoutStore((store) => store.resolvedTheme);
  const setTheme = useLayoutStore((store) => store.setTheme);
  const privacyMode = useLayoutStore((store) => store.privacyMode);
  const togglePrivacyMode = useLayoutStore((store) => store.togglePrivacyMode);

  const nav = useWorkspaceStore((store) => store.nav);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const project = useWorkspaceStore((store) => store.project);
  const recent = useWorkspaceStore((store) => store.recent);
  const files = useWorkspaceStore((store) => store.files);
  const openFolder = useWorkspaceStore((store) => store.openFolder);
  const openPath = useWorkspaceStore((store) => store.openPath);
  const refreshRevision = useWorkspaceStore((store) => store.refreshRevision);

  const run = (action: () => void): void => {
    setOpen(false);
    action();
  };

  return (
    <Dialog.Root open={open} onOpenChange={setOpen}>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-40 bg-[var(--overlay-bg)]" />
        <Dialog.Content
          aria-describedby={undefined}
          className="prism-popover fixed top-[14%] left-1/2 z-50 w-[min(580px,calc(100vw-32px))] -translate-x-1/2 overflow-hidden rounded-[16px] border border-line-strong text-fg outline-none"
        >
          <div aria-hidden="true" className="prism-rim-subtle h-px w-full opacity-90" />
          {/* 顶部聚光灯：一束内核色光从面板上沿洒下来 */}
          <div
            aria-hidden="true"
            className="pointer-events-none absolute -top-24 left-1/2 h-48 w-[440px] -translate-x-1/2 rounded-full bg-[radial-gradient(closest-side,rgba(var(--core-rgb),0.34),transparent)] blur-xl"
          />
          <Dialog.Title className="sr-only">全局命令面板</Dialog.Title>
          <Command label="全局命令面板" className="flex flex-col">
            <Beam size="line" className="block">
              <div className="relative flex h-11 items-center gap-2 border-b border-line px-3.5">
                <Search className="size-3.5 shrink-0 text-accent" aria-hidden="true" />
                <Command.Input
                  placeholder="搜索命令、项目、模式或文件…"
                  className="flex-1 bg-transparent text-[13.5px] text-fg outline-none placeholder:text-fg-faint"
                />
                <Kbd>Esc</Kbd>
              </div>
            </Beam>
            <Command.List className="max-h-[340px] overflow-y-auto p-1.5">
              <Command.Empty className="px-3 py-6 text-center text-[13px] text-fg-faint">
                没有匹配的命令或文件。
              </Command.Empty>

              <Command.Group heading="工作台与视图">
                <Command.Item className={itemClass} onSelect={() => run(() => setNav("coding"))}>
                  <Code2 className="size-3.5 shrink-0 text-accent" aria-hidden="true" />
                  <span className="flex-1">切换到编码工作台</span>
                  {nav === "coding" && <span className="text-[11px] text-fg-faint">当前</span>}
                </Command.Item>
                <Command.Item className={itemClass} onSelect={() => run(() => setNav("audit"))}>
                  <ShieldAlert className="size-3.5 shrink-0 text-accent" aria-hidden="true" />
                  <span className="flex-1">切换到安全审计工作台</span>
                  {nav === "audit" && <span className="text-[11px] text-fg-faint">当前</span>}
                </Command.Item>
                <Command.Item className={itemClass} onSelect={() => run(() => setNav("tasks"))}>
                  <ListChecks className="size-3.5 shrink-0" aria-hidden="true" />
                  <span className="flex-1">打开任务队列</span>
                </Command.Item>
                <Command.Item className={itemClass} onSelect={() => run(() => setNav("projects"))}>
                  <FolderOpen className="size-3.5 shrink-0" aria-hidden="true" />
                  <span className="flex-1">项目简介与知识库</span>
                </Command.Item>
                <Command.Item className={itemClass} onSelect={() => run(() => setNav("extensions"))}>
                  <BookOpen className="size-3.5 shrink-0" aria-hidden="true" />
                  <span className="flex-1">知识库、Skill 与容器扫描</span>
                </Command.Item>
                <Command.Item className={itemClass} onSelect={() => run(() => setNav("settings"))}>
                  <Settings className="size-3.5 shrink-0" aria-hidden="true" />
                  <span className="flex-1">打开设置与真实用量</span>
                </Command.Item>
              </Command.Group>

              <Command.Group heading="常用操作">
                <Command.Item className={itemClass} onSelect={() => run(() => void openFolder())}>
                  <FolderOpen className="size-3.5 shrink-0" aria-hidden="true" />
                  <span className="flex-1">打开本地项目文件夹…</span>
                  <Kbd>Ctrl+O</Kbd>
                </Command.Item>
                <Command.Item
                  disabled={project === null}
                  className={itemClass}
                  onSelect={() => run(() => void refreshRevision())}
                >
                  <RefreshCw className="size-3.5 shrink-0" aria-hidden="true" />
                  <span className="flex-1">重新扫描当前项目版本</span>
                </Command.Item>
                <Command.Item className={itemClass} onSelect={() => run(() => setSidebarOpen(!sidebarOpen))}>
                  <PanelLeft className="size-3.5 shrink-0" aria-hidden="true" />
                  <span className="flex-1">{sidebarOpen ? "收起左侧导航栏" : "展开左侧导航栏"}</span>
                  <Kbd>Ctrl+B</Kbd>
                </Command.Item>
                <Command.Item className={itemClass} onSelect={() => run(() => setWorkOpen(!workOpen))}>
                  <PanelRight className="size-3.5 shrink-0" aria-hidden="true" />
                  <span className="flex-1">{workOpen ? "收起右侧检查器" : "展开右侧检查器"}</span>
                  <Kbd>Ctrl+J</Kbd>
                </Command.Item>
                <Command.Item className={itemClass} onSelect={() => run(() => setTerminalOpen(!terminalOpen))}>
                  <Terminal className="size-3.5 shrink-0" aria-hidden="true" />
                  <span className="flex-1">{terminalOpen ? "收起底部容器终端" : "展开底部容器终端"}</span>
                  <Kbd>Ctrl+`</Kbd>
                </Command.Item>
                <Command.Item
                  className={itemClass}
                  onSelect={() => run(() => setTheme(resolvedTheme === "dark" ? "light" : "dark"))}
                >
                  {resolvedTheme === "dark" ? (
                    <Sun className="size-3.5 shrink-0" aria-hidden="true" />
                  ) : (
                    <Moon className="size-3.5 shrink-0" aria-hidden="true" />
                  )}
                  <span className="flex-1">切换为{resolvedTheme === "dark" ? "浅色" : "深色"}主题</span>
                </Command.Item>
                <Command.Item className={itemClass} onSelect={() => run(togglePrivacyMode)}>
                  {privacyMode ? (
                    <Eye className="size-3.5 shrink-0 text-warn" aria-hidden="true" />
                  ) : (
                    <EyeOff className="size-3.5 shrink-0" aria-hidden="true" />
                  )}
                  <span className="flex-1">{privacyMode ? "关闭隐私脱敏模式" : "开启隐私脱敏模式"}</span>
                  <Kbd>Ctrl+Shift+P</Kbd>
                </Command.Item>
              </Command.Group>

              <Command.Group heading="明暗方案">
                {(["dark", "light"] as const).map((key) => {
                  const meta = schemeMeta[key];
                  return (
                    <Command.Item
                      key={key}
                      value={`scheme theme ${meta.label} ${key}`}
                      className={itemClass}
                      onSelect={() => run(() => setTheme(key))}
                    >
                      <span
                        className="size-3.5 shrink-0 rounded-full border"
                        style={{ background: meta.swatch, borderColor: meta.ring }}
                        aria-hidden="true"
                      />
                      <span className="flex-1">方案：{meta.label}</span>
                      {resolvedTheme === key && <span className="text-[11px] text-accent">当前</span>}
                    </Command.Item>
                  );
                })}
              </Command.Group>

              {recent.length > 0 && (
                <Command.Group heading="最近项目">
                  {recent.map((item) => (
                    <Command.Item
                      key={item.ProjectID}
                      value={`project ${item.Name} ${item.RootPath}`}
                      className={itemClass}
                      onSelect={() => run(() => void openPath(item.RootPath))}
                    >
                      <FolderGit2 className="size-3.5 shrink-0" aria-hidden="true" />
                      <span className="truncate font-medium text-fg">{item.Name}</span>
                      <span className="ml-auto truncate font-mono text-[11px] text-fg-faint">
                        {redactPath(item.RootPath, privacyMode)}
                      </span>
                    </Command.Item>
                  ))}
                </Command.Group>
              )}

              {files.length > 0 && (
                <Command.Group heading={`已浏览文件（前 ${Math.min(files.length, maxPaletteFiles)} 个）`}>
                  {files.slice(0, maxPaletteFiles).map((path) => (
                    <Command.Item
                      key={path}
                      value={`file ${path}`}
                      className={itemClass}
                      onSelect={() => run(() => openFile(path))}
                    >
                      <FileCode className="size-3.5 shrink-0 text-fg-faint" aria-hidden="true" />
                      <span className="truncate font-mono text-xs">{path}</span>
                    </Command.Item>
                  ))}
                </Command.Group>
              )}
            </Command.List>
          </Command>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}
