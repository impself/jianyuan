import { AnimatePresence, motion } from "framer-motion";

import { cn } from "../lib/cn";

export interface SlidingNumberProps {
  value: number;
  /** 格式化后的整串文本；默认直接转字符串。 */
  format?: (value: number) => string;
  className?: string;
}

function Digit({ digit }: { digit: string }) {
  return (
    <span className="relative inline-block h-[1.25em] w-[1ch] overflow-hidden align-bottom">
      <AnimatePresence mode="popLayout" initial={false}>
        <motion.span
          key={digit}
          initial={{ y: "-100%", opacity: 0 }}
          animate={{ y: "0%", opacity: 1 }}
          exit={{ y: "100%", opacity: 0 }}
          transition={{ type: "spring", stiffness: 420, damping: 34 }}
          className="absolute inset-0 flex items-center justify-center"
        >
          {digit}
        </motion.span>
      </AnimatePresence>
    </span>
  );
}

/**
 * SlidingNumber：像机械里程表一样逐位翻滚的数字。
 * 位数变化时整体重排，非数字字符（逗号、小数点、单位）保持静止。
 */
export function SlidingNumber({ value, format, className }: SlidingNumberProps) {
  const text = format ? format(value) : String(value);
  return (
    <span className={cn("num inline-flex items-baseline tabular-nums", className)} aria-label={text}>
      {text.split("").map((char, index) =>
        /\d/.test(char) ? <Digit key={index} digit={char} /> : <span key={index}>{char}</span>,
      )}
    </span>
  );
}
