import { useState } from "react";
import type { CSSProperties, ReactNode } from "react";
import { isMetalFxSupported, MetalFx } from "metal-fx";

import { useCore, useScheme } from "./core";

export interface MetalProps {
  /** 必须是单个宿主元素（按钮、徽标），MetalFx 会按它的圆角与尺寸描边。 */
  children: ReactNode;
  variant?: "button" | "circle";
  strength?: number;
  /** 金属底盘填内核色：主按钮与品牌徽标靠它保持双核身份色，文字仍走 accent-fg。 */
  accent?: boolean;
  /** 与子元素 disabled 同步：整块金属盘一起变淡，而不是只有文字变淡。 */
  disabled?: boolean;
  className?: string;
}

/**
 * Metal：给品牌徽标、王牌主按钮与 E4 勋章镀一层随光标反光的液态金属。
 * WebGL2 不可用时直接渲染子元素，绝不留白。
 *
 * 关键契约：MetalFx 默认把子元素的背景 / 边框 / 阴影全部抹掉（normalizeHostStyles），
 * 让金属环 + 底盘成为唯一表面。所以底盘底色必须由这里给，
 * 否则「bg-accent + text-accent-fg」的子元素会变成透明底上的同色字——直接看不见。
 */
export function Metal({
  children,
  variant = "button",
  strength = 0.9,
  accent = false,
  disabled = false,
  className,
}: MetalProps) {
  const core = useCore();
  const scheme = useScheme();
  const [supported] = useState(() => isMetalFxSupported());
  // metal-fx 在浅色模式与实心 accent 底盘上会渲染出带色散锯齿的硬黑框，且覆盖子元素圆角与投影；
  // 仅在深色模式的非主按钮装饰（徽标、E4 勋章等）上启用金属反光。
  if (!supported || accent || scheme === "light") return <>{children}</>;
  const style: CSSProperties = { background: "var(--prism-pill)" };
  if (disabled) style.opacity = 0.4;
  const classes = [className, disabled ? "metal-dim" : undefined].filter((item) => item !== undefined).join(" ");
  return (
    <MetalFx
      variant={variant}
      preset={core === "hunt" ? "gold" : "silver"}
      theme={scheme}
      strength={strength}
      style={style}
      className={classes}
    >
      {children}
    </MetalFx>
  );
}
