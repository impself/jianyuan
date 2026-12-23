import { Command, Cpu, Eye, EyeOff, GitBranch, Moon, Sun, Terminal, Wifi, WifiOff } from "lucide-react";
import { toast } from "sonner";

import { SlidingNumber } from "../fx/SlidingNumber";
import { Tip } from "../fx/Tip";
import { schemeMeta, useLayoutStore } from "../stores/useLayoutStore";
import { isModelUsable, useWorkspaceStore } from "../stores/useWorkspaceStore";
import { join } from "./ui";

function formatCompactTokens(total: number): string {
  if (total >= 1_000_000) return `${(total / 1_000_000).toFixed(2)}M`;
  if (total >= 1_000) return `${(total / 1_000).toFixed(1)}k`;
  return String(total);
}

interface StatusItemProps {
  tip: string;
  onClick?: () => void;
  className?: string;
  children: React.ReactNode;
}

function StatusItem({ tip, onClick, className, children }: StatusItemProps) {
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
  return <Tip label={tip}>{inner}</Tip>;
}

/**
 * StatusBar 底部 28px 光学遥测栏：全部指标绑定真实数据源。
 * Token 与费用用里程表数字滚动；提示气泡全站共享一枚 layoutId，滑过时跟着飞过去。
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

  const resolvedTheme = useLayoutStore((store) => store.resolvedTheme);
  const toggleScheme = useLayoutStore((store) => store.toggleScheme);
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
  const commit = (revision?.CommitOID ?? "").slice(0, 7);

  return (
    <footer
      aria-label="实时遥测状态栏"
      className="no-drag flex h-7 shrink-0 items-center justify-between border-t border-line bg-side/80 px-1 text-[11px] backdrop-blur-md"
    >
      <div className="flex h-full min-w-0 items-center">
        {project !== null && revision !== null && (
          <StatusItem tip="当前锁定的 Git 版本">
            <GitBranch className="size-3 shrink-0 text-accent" aria-hidden="true" />
            <span className="num truncate text-fg-subtle">
              {project.IsGitRepo ? `${revision.GitBranch ?? "游离 HEAD"}@${commit || "无提交"}` : "普通文件夹"}
            </span>
          </StatusItem>
        )}

        <StatusItem tip={backendReady ? "后端与事件流已连接" : "事件流未连接"}>
          {backendReady ? (
            <Wifi className="size-3 shrink-0 text-ok" aria-hidden="true" />
          ) : (
            <WifiOff className="size-3 shrink-0 text-bad" aria-hidden="true" />
          )}
          <span className={join(backendReady ? "text-fg-subtle" : "text-bad", reconnecting && "text-warn")}>
            {reconnecting ? "重新连接中" : backendReady ? "已连接" : "未连接"}
          </span>
        </StatusItem>

        <StatusItem tip="当前活跃会话数" onClick={() => setNav("tasks")}>
          <span className="num text-fg-subtle">{activeCount}</span>
          <span>活跃</span>
        </StatusItem>
      </div>

      <div className="flex h-full min-w-0 items-center">
        <StatusItem
          tip={`切换到${schemeMeta[resolvedTheme === "dark" ? "light" : "dark"].label}`}
          onClick={() => {
            toggleScheme();
            toast(`已切换到${schemeMeta[resolvedTheme === "dark" ? "light" : "dark"].label}`);
          }}
        >
          {resolvedTheme === "dark" ? (
            <Moon className="size-3 shrink-0 text-accent" aria-hidden="true" />
          ) : (
            <Sun className="size-3 shrink-0 text-accent" aria-hidden="true" />
          )}
          <span className="hidden sm:inline">{schemeMeta[resolvedTheme].label}</span>
        </StatusItem>

        <StatusItem tip="前往设置配置模型与密钥" onClick={() => setNav("settings")} className="max-w-[180px]">
          <Cpu className={join("size-3 shrink-0", usableModel ? "text-fg-faint" : "text-warn")} aria-hidden="true" />
          <span className="truncate font-mono text-fg-subtle">{modelConfig.Model.trim() || "未配置模型"}</span>
        </StatusItem>

        <StatusItem
          tip={`累计已结算 ${totalTokens.toLocaleString("zh-CN")} Tokens · 估算 $${totalUSD.toFixed(4)}`}
          onClick={() => setNav("settings")}
          className="hidden sm:inline-flex"
        >
          <SlidingNumber value={totalTokens} format={formatCompactTokens} className="text-fg-subtle" />
          <span className="text-fg-ghost">tok</span>
          <span className="text-fg-ghost">·</span>
          <SlidingNumber value={totalUSD} format={(value) => `$${value.toFixed(3)}`} />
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
