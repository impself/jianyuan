import type { ReactNode } from "react";

import { cn } from "../lib/cn";

/**
 * TextShimmer：AI 进行态文案的金属扫光。
 * 一道高光沿文字扫过，颜色取自当前内核身份色。
 */
export function TextShimmer({ children, className }: { children: ReactNode; className?: string }) {
  return <span className={cn("text-shimmer", className)}>{children}</span>;
}
