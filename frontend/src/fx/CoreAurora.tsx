import { cn } from "../lib/cn";
import { useCore } from "./core";
import type { Core } from "./core";

const bands: Record<Core, readonly [string, string, string]> = {
  build: ["#22d3ee", "#3b82f6", "#6366f1"],
  hunt: ["#fbbf24", "#fb923c", "#ef4444"],
};

export interface CoreAuroraProps {
  opacity?: number;
  className?: string;
}

/**
 * CoreAurora：铺在空态启动台背后的流动极光。
 * 三团内核色光斑以不同周期漂移，切换编码/审计时整片极光无缝换色。
 * 纯 CSS 实现：不占 WebGL 上下文，也不与代码区的滚动抢帧。
 */
export function CoreAurora({ opacity = 0.5, className }: CoreAuroraProps) {
  const core = useCore();
  const [first, second, third] = bands[core];
  return (
    <div
      aria-hidden="true"
      className={cn("pointer-events-none absolute inset-0 overflow-hidden", className)}
      style={{ opacity }}
    >
      <span className="aurora-blob aurora-1" style={{ background: `radial-gradient(closest-side, ${first}, transparent)` }} />
      <span className="aurora-blob aurora-2" style={{ background: `radial-gradient(closest-side, ${second}, transparent)` }} />
      <span className="aurora-blob aurora-3" style={{ background: `radial-gradient(closest-side, ${third}, transparent)` }} />
    </div>
  );
}
