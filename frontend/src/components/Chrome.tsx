import type { ComponentType } from "react";
import { CircleCheck, Code2, Folder, FolderGit2, FolderOpen, Info, ListChecks, Loader2, Settings, ShieldAlert } from "lucide-react";

import type { Project, Revision } from "../../bindings/yuanjian/internal/store";
import type { NavKey } from "../stores/useWorkspaceStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Chip, Spinner, join } from "./ui";

interface NavItem {
  key: NavKey;
  label: string;
  icon: ComponentType<{ className?: string }>;
  /** color 是两个主模式的专属色：没选中时也用一个小圆点标着，提醒用户青属编码、朱属审计。 */
  color?: string;
  /** divider 表示这一项上方画一条分隔线。 */
  divider?: boolean;
}

const navItems: readonly NavItem[] = [
  { key: "projects", label: "项目", icon: FolderOpen },
  { key: "coding", label: "编码", icon: Code2, color: "bg-jade-400" },
  { key: "audit", label: "审计", icon: ShieldAlert, color: "bg-cinnabar-400" },
  { key: "tasks", label: "任务", icon: ListChecks, divider: true },
  { key: "settings", label: "设置", icon: Settings },
];

const containerHint = "容器隔离在阶段 2 接入 Docker / Podman；当前只支持只读对话与受控编辑。";

function revisionText(project: Project, revision: Revision | null): string {
  if (!project.IsGitRepo) {
    return "普通文件夹";
  }
  const branch = revision?.GitBranch ?? null;
  const commit = revision?.CommitOID ?? null;
  if (branch === null && commit === null) {
    return "Git 仓库 · 无可识别的分支";
  }
  return `${branch ?? "游离 HEAD"} @ ${commit === null ? "尚无提交" : commit.slice(0, 7)}`;
}

/** TitleBar 是窗口内的顶部状态条：品牌、当前项目、分支与提交、容器状态、版本。 */
export function TitleBar() {
  const project = useWorkspaceStore((store) => store.project);
  const revision = useWorkspaceStore((store) => store.revision);
  const version = useWorkspaceStore((store) => store.version);
  const ProjectIcon = project !== null && project.IsGitRepo ? FolderGit2 : Folder;
  return (
    <header className="flex h-10 shrink-0 items-center gap-3 border-b border-ink-800 bg-ink-900 px-3">
      <span
        className="flex size-6 shrink-0 items-center justify-center rounded-[4px] bg-cinnabar-500 text-[13px] leading-none font-bold text-paper-50"
        aria-hidden="true"
      >
        鉴
      </span>
      <span className="shrink-0 text-[13px] font-semibold">源鉴</span>
      <span className="hidden shrink-0 font-mono text-[11px] tracking-[0.2em] text-paper-500 @min-[760px]:inline">YUANJIAN</span>
      <span className="h-4 w-px shrink-0 bg-ink-700" aria-hidden="true" />
      {project === null ? (
        <span className="text-xs text-paper-500">未打开项目</span>
      ) : (
        <>
          <span className="flex min-w-0 items-center gap-1.5 text-xs">
            <ProjectIcon className="size-4 shrink-0 text-paper-500" aria-hidden="true" />
            <span className="truncate font-medium text-paper-50">{project.Name}</span>
          </span>
          <Chip>{revisionText(project, revision)}</Chip>
        </>
      )}
      <Chip title={containerHint} className="ml-auto @max-[900px]:hidden">
        <Info className="size-3" aria-hidden="true" />
        容器未启用
      </Chip>
      <span className="shrink-0 font-mono text-[11px] text-paper-500">v{version}</span>
    </header>
  );
}

/** NavRail 是常驻的窄导航栏：五个入口始终可见，切换只改可见性，不动任何会话状态。 */
export function NavRail({ nav, onSelect }: { nav: NavKey; onSelect: (nav: NavKey) => void }) {
  const codingBusy = useWorkspaceStore((store) => store.modes.coding.activeTaskID !== null);
  const auditBusy = useWorkspaceStore((store) => store.modes.audit.activeTaskID !== null);
  const busy: Partial<Record<NavKey, boolean>> = { coding: codingBusy, audit: auditBusy };
  return (
    <nav aria-label="主导航" className="flex w-[60px] shrink-0 flex-col gap-1 border-r border-ink-800 bg-ink-900 p-1.5">
      {navItems.map((item) => (
        <div key={item.key}>
          {item.divider && <span role="separator" aria-orientation="horizontal" className="mx-2 my-1 block h-px bg-ink-800" />}
          <button
            type="button"
            onClick={() => onSelect(item.key)}
            aria-current={nav === item.key ? "page" : undefined}
            title={item.label}
            className={join(
              "relative flex w-full flex-col items-center gap-1 rounded-md px-1 py-2 text-[11px] transition-colors duration-150 motion-reduce:transition-none",
              nav === item.key
                ? "bg-ink-800 text-paper-50 before:absolute before:inset-y-1.5 before:left-0 before:w-0.5 before:rounded-full before:bg-(--accent)"
                : "text-paper-500 hover:bg-ink-850 hover:text-paper-50",
            )}
          >
            <span className="relative">
              <item.icon className="size-[18px]" aria-hidden="true" />
              {busy[item.key] === true ? (
                <Loader2
                  className="absolute -top-1 -right-1.5 size-3 animate-spin rounded-full bg-ink-900 text-paper-50 motion-reduce:animate-none"
                  aria-label="有提问正在进行"
                />
              ) : (
                item.color !== undefined && (
                  <span className={join("absolute -top-0.5 -right-1 size-1.5 rounded-full ring-2 ring-ink-900", item.color)} />
                )
              )}
            </span>
            <span className="whitespace-nowrap">{item.label}</span>
          </button>
        </div>
      ))}
    </nav>
  );
}

/** StatusBar 是底部的一行细状态：项目根目录、当前锁定的版本，以及当前视图的按键提示。 */
export function StatusBar({ nav }: { nav: NavKey }) {
  const project = useWorkspaceStore((store) => store.project);
  const revision = useWorkspaceStore((store) => store.revision);
  const fileCount = useWorkspaceStore((store) => store.files.length);
  const busy = useWorkspaceStore((store) => store.busy);
  const locked = revision === null ? "" : new Date(revision.CreatedAt).toLocaleTimeString("zh-CN", { hour12: false });
  return (
    <footer className="flex h-[26px] shrink-0 items-center gap-4 overflow-hidden border-t border-ink-800 bg-ink-900 px-3 font-mono text-[11px] text-paper-500">
      <span className="min-w-0 truncate">{project?.RootPath ?? "未打开项目"}</span>
      <span className="ml-auto flex shrink-0 items-center gap-1.5">
        {busy ? (
          <>
            <Spinner />
            正在更新文件清单…
          </>
        ) : (
          project !== null &&
          revision !== null && (
            <>
              <CircleCheck className="size-3 text-jade-400" aria-hidden="true" />
              已锁定 {fileCount} 个可读文件 · {locked}
            </>
          )
        )}
      </span>
      {(nav === "coding" || nav === "audit") && (
        <span className="shrink-0 @max-[920px]:hidden">@ 引用文件 · Enter 发送 · Shift+Enter 换行</span>
      )}
    </footer>
  );
}
