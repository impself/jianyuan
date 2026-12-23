import { useRef } from "react";
import type { ReactNode } from "react";
import { motion, useScroll, useSpring } from "framer-motion";

export interface TimelineEntry {
  id: string;
  title: string;
  time?: string;
  content: ReactNode;
}

/**
 * Timeline：带发光滚动跟踪光束的时间线。
 * 滚动进度驱动一条内核色光束沿轨道下行，一眼看透流水线走到哪一步。
 */
export function Timeline({ entries }: { entries: readonly TimelineEntry[] }) {
  const ref = useRef<HTMLDivElement>(null);
  const { scrollYProgress } = useScroll({ target: ref, offset: ["start 85%", "end 55%"] });
  const scaleY = useSpring(scrollYProgress, { stiffness: 180, damping: 28 });

  return (
    <div ref={ref} className="relative pl-6">
      <div aria-hidden="true" className="absolute top-1 bottom-1 left-2 w-px bg-line-strong" />
      <motion.div
        aria-hidden="true"
        style={{ scaleY, transformOrigin: "top" }}
        className="absolute top-1 bottom-1 left-2 w-px bg-gradient-to-b from-core-1 via-core-2 to-core-3 shadow-[0_0_12px_rgba(var(--core-rgb),0.85)]"
      />
      <ol className="space-y-4">
        {entries.map((entry) => (
          <li key={entry.id} className="relative">
            <span
              aria-hidden="true"
              className="absolute top-1.5 -left-[18px] size-2 rounded-full bg-accent ring-4 ring-[var(--prism-canvas)]"
            />
            <header className="flex items-baseline gap-2">
              <h3 className="text-[13px] font-medium text-fg">{entry.title}</h3>
              {entry.time !== undefined && <span className="num text-[11px] text-fg-ghost">{entry.time}</span>}
            </header>
            <div className="mt-1 text-xs text-fg-subtle">{entry.content}</div>
          </li>
        ))}
      </ol>
    </div>
  );
}
