import { useState } from "react";
import type { ComponentType, ReactNode } from "react";
import { AnimatePresence, motion } from "framer-motion";
import {
  Ban,
  ChevronRight,
  CircleCheck,
  CircleSlash,
  ExternalLink,
  FileSearch,
  FolderSearch,
  ScanSearch,
} from "lucide-react";

import { toolReasonLabel } from "../lib/errors";
import { formatBytes } from "../lib/format";
import { summarizeTools, traceTargetLabel } from "../lib/toolGroups";
import type { ToolTrace } from "../lib/turns";
import { MiniOrb } from "../fx/ThinkingOrb";
import { Chip, join } from "./ui";

const toolIcons: Record<string, ComponentType<{ className?: string }>> = {
  read_file: FileSearch,
  list_dir: FolderSearch,
};

function traceStatus(trace: ToolTrace): ReactNode {
  if (trace.status === "running") {
    return (
      <span className="inline-flex items-center gap-1 text-accent">
        <MiniOrb label="读取中" />
        读取中…
      </span>
    );
  }
  if (trace.status === "unreturned") {
    return (
      <span className="inline-flex items-center gap-1 text-fg-faint">
        <CircleSlash className="size-3" aria-hidden="true" />
        未返回
      </span>
    );
  }
  if (trace.status === "ok") {
    return (
      <span className="inline-flex items-center gap-1 text-ok">
        <CircleCheck className="size-3" aria-hidden="true" />
        <span className="num">{formatBytes(trace.bytes)}</span>
        {trace.truncated ? <span className="text-warn">· 截断</span> : null}
      </span>
    );
  }
  return (
    <span className="inline-flex items-center gap-1 text-warn">
      <Ban className="size-3" aria-hidden="true" />
      <span>拒绝：{toolReasonLabel(trace.reason)}</span>
    </span>
  );
}

interface Props {
  tools: ToolTrace[];
  onOpenFile: (path: string, line: number) => void;
  onInspectTool: (trace: ToolTrace) => void;
}

/**
 * ToolTimeline：无硬框步骤聚合流 + Framer Motion 丝滑折叠展开。
 */
export function ToolTimeline({ tools, onOpenFile, onInspectTool }: Props) {
  const summary = summarizeTools(tools);
  const [userExpanded, setUserExpanded] = useState<boolean | null>(null);
  const open = userExpanded ?? (summary.running > 0 || summary.denied > 0);

  return (
    <div className="w-full">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setUserExpanded(!open)}
        className="group inline-flex h-7 flex-wrap items-center gap-1.5 rounded-full bg-pill px-2.5 text-xs text-fg-subtle transition-colors hover:bg-hover hover:text-fg"
      >
        <ScanSearch className="size-3 shrink-0 text-fg-faint group-hover:text-accent" aria-hidden="true" />
        <span className="font-medium">阅档记录</span>
        <span className="num text-[11px] text-fg-ghost">
          {summary.total} 步 · {formatBytes(summary.totalBytes)}
        </span>
        {summary.running > 0 && (
          <Chip tone="accent" className="h-4 px-1.5 text-[10px]">
            <MiniOrb label="读取中" />
            {summary.running}
          </Chip>
        )}
        {summary.denied > 0 && (
          <Chip tone="warn" className="h-4 px-1.5 text-[10px]">
            {summary.denied} 拒绝
          </Chip>
        )}
        {summary.unreturned > 0 && (
          <Chip tone="neutral" className="h-4 px-1.5 text-[10px]">
            {summary.unreturned} 未返回
          </Chip>
        )}
        <motion.span
          animate={{ rotate: open ? 90 : 0 }}
          transition={{ type: "spring", stiffness: 520, damping: 36 }}
          className="inline-flex"
        >
          <ChevronRight className="size-3 shrink-0 text-fg-ghost" aria-hidden="true" />
        </motion.span>
      </button>

      <AnimatePresence initial={false}>
        {open && (
          <motion.div
            key="tool-body"
            initial={{ opacity: 0, height: 0 }}
            animate={{ opacity: 1, height: "auto" }}
            exit={{ opacity: 0, height: 0 }}
            transition={{ duration: 0.22, ease: [0.16, 1, 0.3, 1] }}
            className="overflow-hidden"
          >
            <ul className="mt-2 ml-2 space-y-1 border-l border-line-strong pl-3">
              {tools.map((trace, index) => {
                const Icon = toolIcons[trace.tool] ?? FileSearch;
                const target = traceTargetLabel(trace);
                return (
                  <li
                    key={trace.callId || `${trace.tool}-${index}`}
                    className={join(
                      "flex min-h-6 items-center gap-2 rounded-[7px] px-1.5 py-0.5 text-xs transition-colors hover:bg-pill",
                    )}
                  >
                    <Icon className="size-3.5 shrink-0 text-fg-ghost" aria-hidden="true" />
                    <span className="shrink-0 font-mono text-[11px] text-fg-faint">{trace.tool}</span>
                    {trace.path !== "" ? (
                      <button
                        type="button"
                        onClick={() => onOpenFile(trace.path, trace.startLine)}
                        title={`在检查器预览 ${trace.path}`}
                        className="min-w-0 truncate rounded-[5px] bg-pill px-1.5 py-[1px] font-mono text-[11.5px] text-fg transition-colors hover:bg-hover hover:text-accent"
                      >
                        {target}
                      </button>
                    ) : (
                      <span className="text-fg-ghost">—</span>
                    )}
                    <span className="ml-auto flex shrink-0 items-center gap-2 text-[11px]">
                      {traceStatus(trace)}
                      <button
                        type="button"
                        onClick={() => onInspectTool(trace)}
                        aria-label={`检视 ${trace.tool} 调用详情`}
                        title="在右侧检查器检视详情"
                        className="rounded-[5px] p-0.5 text-fg-ghost transition-colors hover:bg-hover hover:text-fg"
                      >
                        <ExternalLink className="size-3" aria-hidden="true" />
                      </button>
                    </span>
                  </li>
                );
              })}
            </ul>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
