import { BorderBeam } from "border-beam";
import type { ReactNode } from "react";

import { useCore, useScheme } from "./core";

export type BeamSize = "sm" | "md" | "line" | "pulse-outside" | "pulse-inner";

export interface BeamProps {
  children: ReactNode;
  active?: boolean;
  size?: BeamSize;
  strength?: number;
  className?: string;
}

/**
 * Beam：沿圆角边框匀速游走的柔和光束。
 * 编码内核用冰青（ice），审计内核用琥珀金（gold）；未激活时不渲染任何图层。
 */
export function Beam({ children, active = true, size = "md", strength = 0.85, className }: BeamProps) {
  const core = useCore();
  const scheme = useScheme();
  return (
    <BorderBeam
      size={size}
      colorVariant={core === "hunt" ? "gold" : "ice"}
      theme={scheme}
      active={active}
      strength={strength}
      {...(className === undefined ? {} : { className })}
    >
      {children}
    </BorderBeam>
  );
}
