import { useRef } from "react";
import type { HTMLAttributes, PointerEvent, ReactNode } from "react";

import { cn } from "../lib/cn";

export interface SpotlightCardProps extends HTMLAttributes<HTMLDivElement> {
  children: ReactNode;
}

/**
 * SpotlightCard：鼠标掠过时像手电筒扫过拉丝玻璃 —— 表面光斑与 1px 镜面边框同时被点亮。
 * 光色取 rgba(var(--core-rgb))，所以切换编码/审计时整组卡片一起换色，无需重渲染。
 */
export function SpotlightCard({ children, className, onPointerMove, ...rest }: SpotlightCardProps) {
  const ref = useRef<HTMLDivElement>(null);

  const track = (event: PointerEvent<HTMLDivElement>): void => {
    const el = ref.current;
    if (el !== null) {
      const rect = el.getBoundingClientRect();
      el.style.setProperty("--mx", `${event.clientX - rect.left}px`);
      el.style.setProperty("--my", `${event.clientY - rect.top}px`);
    }
    onPointerMove?.(event);
  };

  return (
    <div
      ref={ref}
      onPointerMove={track}
      className={cn("prism-surface group relative overflow-hidden rounded-[14px] border border-hairline", className)}
      {...rest}
    >
      <div
        aria-hidden="true"
        className="pointer-events-none absolute inset-0 opacity-0 transition-opacity duration-300 group-hover:opacity-100"
        style={{
          background:
            "radial-gradient(280px circle at var(--mx, 50%) var(--my, 0%), rgba(var(--core-rgb), 0.14), transparent 72%)",
        }}
      />
      <div
        aria-hidden="true"
        className="pointer-events-none absolute inset-0 rounded-[inherit] opacity-0 transition-opacity duration-300 group-hover:opacity-100"
        style={{
          padding: "1px",
          background:
            "radial-gradient(190px circle at var(--mx, 50%) var(--my, 0%), rgba(var(--core-rgb), 0.8), transparent 72%)",
          WebkitMask: "linear-gradient(#000 0 0) content-box, linear-gradient(#000 0 0)",
          WebkitMaskComposite: "xor",
          maskComposite: "exclude",
        }}
      />
      {children}
    </div>
  );
}
