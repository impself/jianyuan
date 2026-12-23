import type { ReactElement, ReactNode } from "react";
import { motion } from "framer-motion";
import { Tooltip } from "radix-ui";

export interface TipProps {
  label: ReactNode;
  children: ReactElement;
  side?: "top" | "right" | "bottom" | "left";
}

/**
 * Tip：共享滑动提示气泡。
 * 全站共用同一枚 layoutId，所以在状态栏与工具栏图标之间滑过时，泡泡会跟着飞过去而不是闪现。
 */
export function Tip({ label, children, side = "top" }: TipProps) {
  return (
    <Tooltip.Root>
      <Tooltip.Trigger asChild>{children}</Tooltip.Trigger>
      <Tooltip.Portal>
        <Tooltip.Content side={side} sideOffset={8} className="z-50 outline-none">
          <motion.div
            layoutId="yuanjian-tip"
            transition={{ type: "spring", stiffness: 520, damping: 40 }}
            className="prism-popover rounded-[8px] border border-line-strong px-2.5 py-1 text-[11px] text-fg"
          >
            {label}
          </motion.div>
        </Tooltip.Content>
      </Tooltip.Portal>
    </Tooltip.Root>
  );
}
