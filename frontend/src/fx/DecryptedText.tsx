import { useEffect, useState } from "react";

import { cn } from "../lib/cn";

const glyphs = "!<>-_/[]{}—=+*^?#01";

export interface DecryptedTextProps {
  text: string;
  /** 每个字符显影的间隔毫秒数。 */
  speed?: number;
  className?: string;
}

/**
 * DecryptedText：黑客解密式文字显影。
 * 未显影的字符用随机符号滚动，到位后逐位还原成原文；系统开启减少动态效果时直接显示原文。
 */
export function DecryptedText({ text, speed = 34, className }: DecryptedTextProps) {
  const [shown, setShown] = useState(text);

  useEffect(() => {
    if (window.matchMedia("(prefers-reduced-motion: reduce)").matches) {
      setShown(text);
      return;
    }
    let revealed = 0;
    const timer = window.setInterval(() => {
      revealed = Math.min(text.length, revealed + 1);
      setShown(
        text
          .split("")
          .map((char, index) => {
            if (index < revealed || char === " ") return char;
            return glyphs[Math.floor(Math.random() * glyphs.length)] ?? "•";
          })
          .join(""),
      );
      if (revealed >= text.length) window.clearInterval(timer);
    }, speed);
    return () => window.clearInterval(timer);
  }, [text, speed]);

  return (
    <span className={cn("font-mono", className)} aria-label={text}>
      {shown}
    </span>
  );
}
