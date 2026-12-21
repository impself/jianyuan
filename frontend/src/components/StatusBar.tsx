import { Activity, Command, Cpu, Eye, EyeOff, Folder, GitBranch, Terminal, Wifi, WifiOff } from "lucide-react";
import { Tooltip } from "radix-ui";
import { toast } from "sonner";

import type { PaletteKey } from "../stores/useLayoutStore";
import { paletteMeta, useLayoutStore } from "../stores/useLayoutStore";
import { isModelUsable, useWorkspaceStore } from "../stores/useWorkspaceStore";
import { join } from "./ui";

const paletteOrder: readonly PaletteKey[] = ["obsidian", "warm", "crystal", "alabaster"];

function StatusItem({
  tip,
  onClick,
  className,
  children,
}: {
  tip: string;
  onClick?: () => void;
  className?: string;
  children: React.ReactNode;
}) {
  const inner = onClick ? (
    <button
      type="button"
      onClick={onClick}
      className={join(
        "inline-flex h-full items-center gap-1.5 px-2.5 text-[11px] leading-none text-fg-faint transition-colors hover:bg-hover hover:text-fg",
        className,
      )}
    >
      {children}
    </button>
  ) : (
    <span className={join("inline-flex h-full items-center gap-1.5 px-2.5 text-[11px] leading-none text-fg-faint", className)}>
      {children}
    </span>
  );
  return (
    <Tooltip.Root>
      <Tooltip.Trigger asChild>{inner}</Tooltip.Trigger>
      <Tooltip.Portal>
        <Tooltip.Content
          side="top"
          sideOffset={6}
          className="prism-popover z-50 rounded-[8px] border border-line-strong px-2.5 py-1 text-[11px] text-fg"
        >
          {tip}
        </Tooltip.Content>
      </Tooltip.Portal>
    </Tooltip.Root>
  );
}

function formatCompactTokens(total: number): string {
  if (total >= 1_000_000) return `${(total / 1_000_000).toFixed(2)}M`;
  if (total >= 1_000) return `${(total / 1_000).toFixed(1)}k`;
  return String(total);
}

/**
 * StatusBar 底部 28px 轻盈光学遥测状态栏：全部指标绑定真实数据源，并内置 4 套色板圆点一键切换。
 */
export function StatusBar() {
  const project = useWorkspaceStore((store) => store.project);
  const revision = useWorkspaceStore((store) => store.revision);
  const eventURL = useWorkspaceStore((store) => store.eventURL);
  const modelConfig = useWorkspaceStore((store) => store.modelConfig);
  const providers = useWorkspaceStore((store) => store.providers);
  const usage = useWorkspaceStore((store) => store.usage);
  const coding = useWorkspaceStore((store) => store.modes.coding);
  const audit = useWorkspaceStore((store) => store.modes.audit);
  const setNav = useWorkspaceStore((store) => store.setNav);

  const palette = useLayoutStore((store) => store.palette);
  const setPalette = useLayoutStore((store) => store.setPalette);
  const privacyMode = useLayoutStore((store) => store.privacyMode);
  const togglePrivacyMode = useLayoutStore((store) => store.togglePrivacyMode);
  const setCommandOpen = useLayoutStore((store) => store.setCommandOpen);
  const terminalOpen = useLayoutStore((store) => store.terminalOpen);
  const setTerminalOpen = useLayoutStore((store) => store.setTerminalOpen);

  const activeCount = (coding.activeTaskID !== null ? 1 : 0) + (audit.activeTaskID !== null ? 1 : 0);
  const reconnecting = coding.notice?.text.includes("重新连接") || audit.notice?.text.includes("重新连接");
  const backendReady = eventURL !== "";
  const usableModel = isModelUsable(modelConfig, providers);

  const totalTokens = usage.reduce((sum, row) => sum + row.InputTokens + row.OutputTokens, 0);
  const totalUSD = usage.reduce((sum, row) => sum + row.EstimatedUSD, 0);
  const commitShort = (revision?.CommitOID ?? "").slice(0, 7);

  return (
    <footer
      aria-label="实时状态栏"
      className="flex h-[28px] shrink-0 items-center justify-between overflow-hidden border-t border-line bg-side/95 select-none"
    >
      <div className="flex h-full min-w-0 items-center">
        <StatusItem tip={project ? "查看项目详情与读取范围" : "打开本地项目"} onClick={() => setNav("projects")} className="max-w-[260px]">
          {project === null ? (
            <>
              <Folder className="size-3 shrink-0 text-fg-ghost" aria-hidden="true" />
              <span className="truncate">未打开项目</span>
            </>
          ) : project.IsGitRepo ? (
            <>
              <GitBranch className="size-3 shrink-0 text-accent" aria-hidden="true" />
              <span className="truncate font-mono text-fg-subtle">{revision === null ? project.Name : revision.GitBranch ?? "HEAD"}</span>
              {commitShort !== "" && <span className="num text-fg-ghost">@{commitShort}</span>}
            </>
          ) : (
            <>
              <Folder className="size-3 shrink-0 text-fg-faint" aria-hidden="true" />
              <span className="truncate text-fg-subtle">{project.Name}</span>
            </>
          )}
        </StatusItem>

        <StatusItem
          tip={!backendReady ? "后端回环事件服务未就绪" : reconnecting ? "事件流正在尝试按序号重连" : "后端与回环事件流连接正常"}
        >
          {!backendReady ? (
            <>
              <WifiOff className="size-3 shrink-0 text-bad" aria-hidden="true" />
              <span className="text-bad">未连接</span>
            </>
          ) : reconnecting ? (
            <>
              <Wifi className="size-3 shrink-0 text-warn" aria-hidden="true" />
              <span className="text-warn">重连中</span>
            </>
          ) : (
            <>
              <span className="size-1.5 shrink-0 rounded-full bg-ok shadow-[0_0_6px_var(--prism-ok)]" aria-hidden="true" />
              <span className="hidden sm:inline">已连接</span>
            </>
          )}
        </StatusItem>

        <StatusItem tip="查看任务中心" onClick={() => setNav("tasks")}>
          <Activity
            className={join("size-3 shrink-0", activeCount > 0 ? "pulse-dot text-accent" : "text-fg-ghost")}
            aria-hidden="true"
          />
          <span className="num">{activeCount}</span>
          <span className="hidden md:inline">{activeCount > 0 ? "运行中" : "空闲"}</span>
        </StatusItem>
      </div>

      <div className="flex h-full shrink-0 items-center">
        {/* Obsidian Prism 经典四色光学色板快速切换圆点 */}
        <div role="group" aria-label="快捷色板切换" className="hidden h-full items-center gap-1.5 px-2.5 md:flex">
          {paletteOrder.map((key) => {
            const meta = paletteMeta[key];
            const selected = palette === key;
            return (
              <Tooltip.Root key={key}>
                <Tooltip.Trigger asChild>
                  <button
                    type="button"
                    aria-label={`切换到${meta.label}`}
                    aria-pressed={selected}
                    onClick={() => {
                      setPalette(key);
                      toast(`已切换到${meta.label}`);
                    }}
                    style={{ background: meta.swatch, borderColor: selected ? meta.ring : "var(--prism-border-default)" }}
                    className={join(
                      "size-3 rounded-full border transition-transform hover:scale-125",
                      selected && "ring-1 ring-offset-1 ring-offset-[var(--prism-side)]",
                    )}
                  />
                </Tooltip.Trigger>
                <Tooltip.Portal>
                  <Tooltip.Content
                    side="top"
                    sideOffset={6}
                    className="prism-popover z-50 rounded-[8px] border border-line-strong px-2 py-1 text-[11px] text-fg"
                  >
                    {meta.label}
                  </Tooltip.Content>
                </Tooltip.Portal>
              </Tooltip.Root>
            );
          })}
        </div>

        <StatusItem tip="前往设置配置模型与密钥" onClick={() => setNav("settings")} className="max-w-[180px]">
          <Cpu className={join("size-3 shrink-0", usableModel ? "text-fg-faint" : "text-warn")} aria-hidden="true" />
          <span className="truncate font-mono text-fg-subtle">{modelConfig.Model.trim() || "未配置模型"}</span>
        </StatusItem>

        <StatusItem
          tip={`累计已结算 ${totalTokens.toLocaleString("zh-CN")} Tokens · 估算 $${totalUSD.toFixed(4)}（上限熔断阶段 3 接入）`}
          onClick={() => setNav("settings")}
          className="hidden sm:inline-flex"
        >
          <span className="num text-fg-subtle">{formatCompactTokens(totalTokens)} tok</span>
          <span className="text-fg-ghost">·</span>
          <span className="num">${totalUSD.toFixed(3)}</span>
        </StatusItem>

        <StatusItem
          tip="切换隐私脱敏（Ctrl+Shift+P）"
          onClick={() => {
            const next = !privacyMode;
            togglePrivacyMode();
            toast(next ? "已开启隐私脱敏模式" : "已关闭隐私脱敏模式");
          }}
        >
          {privacyMode ? (
            <EyeOff className="size-3 shrink-0 text-warn" aria-hidden="true" />
          ) : (
            <Eye className="size-3 shrink-0 text-fg-ghost" aria-hidden="true" />
          )}
        </StatusItem>

        <StatusItem tip="打开或收起容器终端（Ctrl+`）" onClick={() => setTerminalOpen(!terminalOpen)}>
          <Terminal className={join("size-3 shrink-0", terminalOpen ? "text-accent" : "text-fg-ghost")} aria-hidden="true" />
          <span className={join("hidden sm:inline", terminalOpen && "text-accent")}>终端</span>
        </StatusItem>

        <StatusItem tip="打开命令面板（Ctrl+K）" onClick={() => setCommandOpen(true)}>
          <Command className="size-3 shrink-0 text-fg-ghost" aria-hidden="true" />
          <span className="num">Ctrl+K</span>
        </StatusItem>
      </div>
    </footer>
  );
}
