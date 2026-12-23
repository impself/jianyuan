import { useState } from "react";
import { AnimatePresence, motion } from "framer-motion";

import { cn } from "../lib/cn";
import { ThinkingOrb } from "./ThinkingOrb";

export interface IslandTask {
  id: string;
  title: string;
  detail: string;
}

export interface DynamicIslandProps {
  tasks: readonly IslandTask[];
  idleLabel?: string;
  className?: string;
}

/**
 * DynamicIsland：全站专属 AI 灵动岛。
 * 平时收成一枚极简药丸；一旦有任务在跑，悬停即丝滑展开真实阶段与并发细节。
 */
export function DynamicIsland({ tasks, idleLabel = "待命", className }: DynamicIslandProps) {
  const [open, setOpen] = useState(false);
  const active = tasks[0];

  return (
    <motion.div
      layout
      transition={{ type: "spring", stiffness: 420, damping: 34 }}
      onPointerEnter={() => setOpen(true)}
      onPointerLeave={() => setOpen(false)}
      role="status"
      aria-live="polite"
      className={cn(
        "prism-popover flex max-w-[min(520px,92%)] items-center gap-2 rounded-full border border-line-strong px-2.5 py-1",
        className,
      )}
    >
      <ThinkingOrb
        state={active === undefined ? "breathing" : "working"}
        size={20}
        label={active === undefined ? idleLabel : active.title}
      />
      <AnimatePresence mode="popLayout" initial={false}>
        {open && active !== undefined ? (
          <motion.div
            key="island-open"
            initial={{ opacity: 0, width: 0 }}
            animate={{ opacity: 1, width: "auto" }}
            exit={{ opacity: 0, width: 0 }}
            transition={{ duration: 0.2, ease: [0.16, 1, 0.3, 1] }}
            className="flex items-center gap-2 overflow-hidden"
          >
            <span className="truncate text-xs font-medium text-fg">{active.title}</span>
            <span className="truncate text-[11px] text-fg-faint">{active.detail}</span>
            {tasks.length > 1 && (
              <span className="num shrink-0 rounded-full bg-pill px-1.5 text-[10px] text-fg-subtle">
                +{tasks.length - 1}
              </span>
            )}
          </motion.div>
        ) : (
          <motion.span
            key="island-closed"
            initial={{ opacity: 0 }}
            animate={{ opacity: 1 }}
            exit={{ opacity: 0 }}
            transition={{ duration: 0.16 }}
            className="truncate text-[11.5px] text-fg-subtle"
          >
            {active === undefined ? idleLabel : active.title}
          </motion.span>
        )}
      </AnimatePresence>
    </motion.div>
  );
}
