import { ThinkingOrb as Orb } from "thinking-orbs";
import type { OrbSize, OrbState } from "thinking-orbs";

import { cn } from "../lib/cn";
import { useInk, useScheme } from "./core";

export interface ThinkingOrbProps {
  state?: OrbState;
  size?: OrbSize;
  speed?: number;
  label?: string;
  className?: string;
}

/**
 * ThinkingOrb：替换全站简陋的转圈 Loader。
 * 光学点阵呼吸球随双核切换色温（冰青 / 琥珀），并自动适配明暗底色。
 */
export function ThinkingOrb({ state = "working", size = 20, speed = 1, label = "正在处理", className }: ThinkingOrbProps) {
  const ink = useInk();
  const scheme = useScheme();
  return <Orb state={state} size={size} theme={scheme} color={ink} speed={speed} className={className} aria-label={label} />;
}

/** MiniOrb：行内小尺寸版本（14px），用于替换列表与标题里的转圈图标。 */
export function MiniOrb({ label = "正在处理", className }: { label?: string; className?: string }) {
  return (
    <span className={cn("inline-flex size-3.5 shrink-0 items-center justify-center", className)}>
      <ThinkingOrb label={label} className="origin-center scale-[0.7]" />
    </span>
  );
}
