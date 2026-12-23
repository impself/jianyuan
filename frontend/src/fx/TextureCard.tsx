import type { HTMLAttributes, ReactNode } from "react";

import { cn } from "../lib/cn";

export interface TextureCardProps extends HTMLAttributes<HTMLDivElement> {
  children: ReactNode;
  /** 仪式态：额外加一层内核色顶光，用于「草案已暂存」这类需要被记住的时刻。 */
  sheen?: boolean;
  /** 内容层类名：卡片自身只负责边框、噪点与高光，布局交给内容层。 */
  contentClassName?: string;
}

/**
 * TextureCard：带精细磨砂噪点与内高光的物理触感卡片。
 * 噪点消除塑料平涂感，顶部 1px 高光模拟打磨过的玻璃边缘；不做任何动画，滚动零负担。
 */
export function TextureCard({ children, className, sheen = false, contentClassName, ...rest }: TextureCardProps) {
  return (
    <div
      className={cn("prism-surface prism-grain relative overflow-hidden rounded-[14px] border border-hairline", className)}
      {...rest}
    >
      <div
        aria-hidden="true"
        className="pointer-events-none absolute inset-x-0 top-0 h-px"
        style={{
          background: "linear-gradient(90deg, transparent 8%, rgba(var(--core-rgb), 0.6) 50%, transparent 92%)",
        }}
      />
      {sheen && (
        <div
          aria-hidden="true"
          className="pointer-events-none absolute -top-20 left-1/2 h-40 w-[110%] -translate-x-1/2"
          style={{ background: "radial-gradient(closest-side, rgba(var(--core-rgb), 0.16), transparent)" }}
        />
      )}
      <div className={cn("relative", contentClassName)}>{children}</div>
    </div>
  );
}
