import { useState } from "react";
import { AnimatePresence, motion } from "framer-motion";
import { ChevronRight, Sparkles } from "lucide-react";

import { redactText } from "../lib/redact";
import { useLayoutStore } from "../stores/useLayoutStore";
import { TextShimmer } from "../fx/TextShimmer";
import { MiniOrb } from "../fx/ThinkingOrb";
import { join } from "./ui";

interface Props {
  text: string;
  streaming: boolean;
}

/**
 * ReasoningBlock：无硬框思考流 + Framer Motion 丝滑高度展开与透明度过渡。
 * 流式思考期间自动展开；正文开始输出或本轮结束后自动折叠；尊重用户手动切换。
 */
export function ReasoningBlock({ text, streaming }: Props) {
  const privacyMode = useLayoutStore((store) => store.privacyMode);
  const [userExpanded, setUserExpanded] = useState<boolean | null>(null);
  const open = userExpanded ?? streaming;
  const display = redactText(text, privacyMode);

  return (
    <div className="w-full">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setUserExpanded(!open)}
        className="group inline-flex h-7 items-center gap-1.5 rounded-full bg-pill px-2.5 text-xs text-fg-subtle transition-colors hover:bg-hover hover:text-fg"
      >
        {streaming ? (
          <MiniOrb label="正在思考" />
        ) : (
          <Sparkles className="size-3 shrink-0 text-accent/85" aria-hidden="true" />
        )}
        <span className={join("font-medium", streaming ? "text-accent" : "text-fg-subtle group-hover:text-fg")}>
          {streaming ? <TextShimmer>正在思考…</TextShimmer> : "思考过程"}
        </span>
        <span className="num text-[11px] text-fg-ghost">{text.length}</span>
        <motion.span
          animate={{ rotate: open ? 90 : 0 }}
          transition={{ type: "spring", stiffness: 520, damping: 36 }}
          className="inline-flex"
        >
          <ChevronRight className="size-3 shrink-0 text-fg-ghost" aria-hidden="true" />
        </motion.span>
      </button>

      <AnimatePresence initial={false}>
        {open && (
          <motion.div
            key="reasoning-body"
            initial={{ opacity: 0, height: 0 }}
            animate={{ opacity: 1, height: "auto" }}
            exit={{ opacity: 0, height: 0 }}
            transition={{ duration: 0.22, ease: [0.16, 1, 0.3, 1] }}
            className="overflow-hidden"
          >
            <div className="mt-2 ml-2 border-l-2 border-[var(--prism-thought-rail)] pl-3.5">
              <p className="max-h-72 overflow-y-auto whitespace-pre-wrap break-words font-mono text-[12px] leading-[1.68] text-fg-faint">
                {display}
              </p>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  );
}
