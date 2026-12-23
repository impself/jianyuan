import type { ReactNode } from "react";

import { cn } from "../lib/cn";

export interface StarBorderProps {
  children: ReactNode;
  className?: string;
}

/**
 * StarBorder：随光标流动的 1px 光边。
 * 一枚内核色锥形光束在外圈匀速旋转，内层用不透明底色盖住中心，只留下边框那一圈亮。
 */
export function StarBorder({ children, className }: StarBorderProps) {
  return (
    <span className={cn("star-border relative inline-flex overflow-hidden rounded-[10px] p-px", className)}>
      <span className="relative z-10 inline-flex rounded-[9px] bg-[var(--prism-elevated)]">{children}</span>
    </span>
  );
}
