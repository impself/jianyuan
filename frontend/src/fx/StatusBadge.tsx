import type { ComponentType } from "react";
import {
  AlertTriangle,
  Archive,
  Award,
  CircleCheck,
  CircleDashed,
  CircleHelp,
  CircleSlash,
  Clock,
  Cpu,
  CreditCard,
  Database,
  FileDiff,
  FileSearch,
  Flame,
  FlaskConical,
  GitBranchPlus,
  History,
  Info,
  KeyRound,
  Loader,
  Lock,
  OctagonAlert,
  Pause,
  ScanSearch,
  ShieldAlert,
  ShieldCheck,
  ShieldHalf,
  Sparkles,
  Terminal,
  ThumbsDown,
  ThumbsUp,
  TriangleAlert,
  Wrench,
} from "lucide-react";

import { cn } from "../lib/cn";
import type { StatusMeta, Tone } from "../lib/status";

type Glyph = ComponentType<{ className?: string }>;

/** 只引入用得到的图标：按名字动态取图标会把整个 lucide 图标集打进包里。 */
const glyphs: Record<string, Glyph> = {
  AlertTriangle,
  Archive,
  Award,
  CircleCheck,
  CircleDashed,
  CircleHelp,
  CircleSlash,
  Clock,
  Cpu,
  CreditCard,
  Database,
  FileDiff,
  FileSearch,
  Flame,
  FlaskConical,
  GitBranchPlus,
  History,
  Info,
  KeyRound,
  Loader,
  Lock,
  OctagonAlert,
  Pause,
  ScanSearch,
  ShieldAlert,
  ShieldCheck,
  ShieldHalf,
  Sparkles,
  Terminal,
  ThumbsDown,
  ThumbsUp,
  TriangleAlert,
  Wrench,
};

const toneClass: Record<Tone, string> = {
  neutral: "border-line bg-pill text-fg-subtle",
  accent: "border-accent-border bg-accent-soft text-accent",
  ok: "border-ok/30 bg-ok-soft text-ok",
  warn: "border-warn/30 bg-warn-soft text-warn",
  bad: "border-bad/35 bg-bad-soft text-bad",
};

export interface StatusBadgeProps {
  meta: StatusMeta;
  size?: "sm" | "md";
  className?: string;
}

/** StatusBadge：中文标签 + 图标 + 语义色的统一状态徽章，原始英文枚举只留在悬停提示里。 */
export function StatusBadge({ meta, size = "sm", className }: StatusBadgeProps) {
  const Icon = glyphs[meta.icon] ?? CircleDashed;
  return (
    <span
      title={meta.hint}
      className={cn(
        "inline-flex shrink-0 items-center gap-1 rounded-full border font-medium",
        size === "sm" ? "h-5 px-2 text-[11px]" : "h-6 px-2.5 text-xs",
        toneClass[meta.tone],
        className,
      )}
    >
      <Icon
        className={cn("size-3 shrink-0", meta.icon === "Loader" && "animate-spin motion-reduce:animate-none")}
        aria-hidden="true"
      />
      {meta.label}
    </span>
  );
}
