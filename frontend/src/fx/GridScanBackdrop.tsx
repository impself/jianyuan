import { cn } from "../lib/cn";

/**
 * GridScanBackdrop：安全审计驾驶舱顶部的 3D 扫描光束微肌理。
 * 透视网格向远处延伸，一道扫描光束自上而下反复掠过；透明度极低，绝不抢代码与证据的风头。
 */
export function GridScanBackdrop({ className }: { className?: string }) {
  return (
    <div aria-hidden="true" className={cn("pointer-events-none absolute inset-0 overflow-hidden", className)}>
      <div className="grid-scan-plane" />
      <div className="grid-scan-beam" />
    </div>
  );
}
