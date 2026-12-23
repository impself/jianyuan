import { memo } from "react";
import type { ComponentType } from "react";
import { motion } from "framer-motion";
import { AlertTriangle, CircleCheck, CircleSlash, Loader2 } from "lucide-react";

import type { ChatTurn } from "../../bindings/yuanjian/internal/app";
import { failureLabel, finishLabel } from "../lib/errors";
import { redactText } from "../lib/redact";
import { readTurn } from "../lib/turns";
import type { ToolTrace, TurnView } from "../lib/turns";
import { useLayoutStore } from "../stores/useLayoutStore";
import { Markdown } from "./Markdown";
import { ReasoningBlock } from "./ReasoningBlock";
import { ToolTimeline } from "./ToolTimeline";
import { TextShimmer } from "../fx/TextShimmer";
import { ThinkingOrb } from "../fx/ThinkingOrb";
import { Pill, join } from "./ui";

function Prompt({ text, redacted }: { text: string; redacted: boolean }) {
  const safe = redactText(text, redacted);
  return (
    <p className="text-[13.5px] leading-[1.64] break-words whitespace-pre-wrap text-fg">
      {safe.split(/(@[^\s@]+)/g).map((part, index) =>
        part.startsWith("@") ? (
          <code
            key={index}
            className="rounded-[6px] bg-accent-soft px-1.5 py-[1px] font-mono text-[12px] text-accent"
          >
            {part}
          </code>
        ) : (
          part
        ),
      )}
    </p>
  );
}

type StatusTone = "run" | "ok" | "warn" | "off" | "bad";

const statusTone: Record<StatusTone, string> = {
  run: "border-accent-border bg-accent-soft text-accent",
  ok: "border-transparent bg-transparent px-0 text-fg-ghost",
  warn: "border-warn/30 bg-warn-soft text-warn",
  off: "border-transparent bg-transparent px-0 text-fg-faint",
  bad: "border-bad/35 bg-bad-soft text-bad",
};

const statusIcon: Record<StatusTone, ComponentType<{ className?: string }>> = {
  run: Loader2,
  ok: CircleCheck,
  warn: AlertTriangle,
  off: CircleSlash,
  bad: AlertTriangle,
};

function turnStatus(view: TurnView): { tone: StatusTone; text: string } {
  if (view.tone === "run") {
    const waiting = view.answer === "" && view.tools.length === 0;
    return { tone: "run", text: waiting ? "正在思考…" : "正在生成…" };
  }
  if (view.tone === "bad") {
    const code = view.failureCode;
    return { tone: "bad", text: code === null || code === "" ? "失败" : "失败：" + failureLabel(code) };
  }
  if (view.tone === "ok") {
    return { tone: "ok", text: "已完成" };
  }
  if (view.finishReason === "cancelled" || view.finishReason === "interrupted") {
    return { tone: "off", text: finishLabel(view.finishReason) };
  }
  return { tone: "warn", text: "回答未完成：" + finishLabel(view.finishReason ?? "") };
}

function TurnStatus({ view }: { view: TurnView }) {
  const status = turnStatus(view);
  const Icon = statusIcon[status.tone];
  return (
    <div className="flex flex-wrap items-center gap-2 pt-0.5">
      {status.tone === "run" ? (
        <span className="inline-flex items-center gap-2 rounded-full border border-accent-border bg-accent-soft px-2.5 py-1">
          <ThinkingOrb size={20} label={status.text} />
          <TextShimmer className="text-[11px] font-medium">{status.text}</TextShimmer>
        </span>
      ) : (
        <Pill key={status.tone} className={join("h-5 px-2 text-[11px]", statusTone[status.tone])}>
          <Icon className={join("size-3 shrink-0", status.tone === "ok" && "text-ok")} aria-hidden="true" />
          {status.text}
        </Pill>
      )}
    </div>
  );
}

interface TurnProps {
  turn: ChatTurn;
  onOpenFile: (path: string, line: number) => void;
  onInspectTool: (trace: ToolTrace) => void;
}

/**
 * TurnArticle 是一轮对话：用户提问靠右（熏黑/冷晶柔光微气泡），AI 回复靠左（无硬框思考流 → 步骤时间线 → 舒展正文）。
 */
export const TurnArticle = memo(function TurnArticle({ turn, onOpenFile, onInspectTool }: TurnProps) {
  const privacyMode = useLayoutStore((store) => store.privacyMode);
  const view = readTurn(turn);
  return (
    <motion.article
      initial={{ opacity: 0, y: 8 }}
      animate={{ opacity: 1, y: 0 }}
      transition={{ duration: 0.28, ease: [0.16, 1, 0.3, 1] }}
      className="flex flex-col gap-3.5"
    >
      {view.prompt !== "" && (
        <div className="prism-bubble-user max-w-[78%] self-end rounded-[18px] rounded-br-[6px] px-4 py-2.5">
          <Prompt text={view.prompt} redacted={privacyMode} />
        </div>
      )}

      <div className="flex w-full max-w-[94%] flex-col gap-2.5 self-start">
        {view.thinking !== "" && <ReasoningBlock text={view.thinking} streaming={view.isThinking} />}
        {view.tools.length > 0 && (
          <ToolTimeline tools={view.tools} onOpenFile={onOpenFile} onInspectTool={onInspectTool} />
        )}
        {view.answer !== "" && (
          <div className={join("min-w-0 pt-0.5", view.tone === "run" && "streaming-caret")}>
            <Markdown text={redactText(view.answer, privacyMode)} />
          </div>
        )}
        <TurnStatus view={view} />
      </div>
    </motion.article>
  );
});
