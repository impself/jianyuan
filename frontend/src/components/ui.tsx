import type { ButtonHTMLAttributes, ComponentType, ReactNode } from "react";
import { AlertTriangle, CircleCheck, Info, Loader2 } from "lucide-react";

/** join 把非空的类名片段拼起来，免得为了拼类名再引一个依赖。 */
export function join(...parts: (string | false | null | undefined)[]): string {
  return parts.filter(Boolean).join(" ");
}

type ButtonVariant = "primary" | "secondary" | "ghost";
type ButtonSize = "default" | "small" | "icon";

// 尺寸和外观只通过 variant、size 选择：同一个属性写两个类时，生效的取决于样式表顺序而不是书写顺序，
// 在调用处用类名覆盖基础样式很容易被悄悄盖掉。
const buttonVariants: Record<ButtonVariant, string> = {
  primary: "bg-(--accent) font-medium text-(--accent-ink) hover:bg-(--accent-strong)",
  secondary: "border border-ink-700 bg-ink-850 text-paper-50 hover:bg-ink-800",
  ghost: "text-paper-300 hover:bg-ink-800 hover:text-paper-50",
};

const buttonSizes: Record<ButtonSize, string> = {
  default: "h-8 px-3",
  small: "h-7 px-2",
  icon: "h-7 w-7 justify-center",
};

interface ButtonProps extends ButtonHTMLAttributes<HTMLButtonElement> {
  variant?: ButtonVariant;
  size?: ButtonSize;
}

export function Button({ variant = "secondary", size = "default", className, type = "button", ...props }: ButtonProps) {
  return (
    <button
      type={type}
      className={join(
        "inline-flex shrink-0 items-center gap-1.5 rounded-md text-xs transition-colors duration-150 motion-reduce:transition-none",
        "disabled:cursor-not-allowed disabled:opacity-40",
        buttonVariants[variant],
        buttonSizes[size],
        className,
      )}
      {...props}
    />
  );
}

// 输入控件的共同外观：不含内边距和字号，调用处需要不同的内边距时以它为底自己组合。
export const fieldLook =
  "w-full rounded-md border border-ink-700 bg-ink-900 text-paper-50 outline-none transition-colors duration-150 motion-reduce:transition-none placeholder:text-paper-500 focus:border-(--accent) disabled:cursor-not-allowed disabled:opacity-40";

// 这两组是完整的输入控件样式；用了它们就不要再追加 padding 或 text-* 类，否则谁生效取决于样式表顺序。
export const fieldClass = join(fieldLook, "px-2.5 py-1.5 text-[13px]");
export const monoFieldClass = join(fieldLook, "px-2.5 py-1.5 font-mono text-xs leading-5");

export function Field({ label, htmlFor, hint, children }: { label: string; htmlFor: string; hint?: string; children: ReactNode }) {
  return (
    <div className="space-y-1">
      <label htmlFor={htmlFor} className="block text-xs font-medium text-paper-300">
        {label}
      </label>
      {children}
      {hint !== undefined && <p className="text-xs text-paper-500">{hint}</p>}
    </div>
  );
}

type BannerTone = "info" | "ok" | "warn" | "bad";

const bannerTones: Record<BannerTone, { icon: ComponentType<{ className?: string }>; className: string }> = {
  info: { icon: Info, className: "border-ink-700 bg-ink-850 text-paper-300" },
  ok: { icon: CircleCheck, className: "border-jade-500/40 bg-jade-500/10 text-jade-300" },
  warn: { icon: AlertTriangle, className: "border-brass-400/40 bg-brass-400/10 text-brass-300" },
  bad: { icon: AlertTriangle, className: "border-cinnabar-500/50 bg-cinnabar-500/10 text-cinnabar-300" },
};

/** Banner 是一条带图标的状态提示；action 可以放“前往设置”这类一键动作。 */
export function Banner({ tone = "info", action, children }: { tone?: BannerTone; action?: ReactNode; children: ReactNode }) {
  const { icon: Icon, className } = bannerTones[tone];
  return (
    <div role={tone === "bad" ? "alert" : "status"} className={join("flex items-center gap-2 rounded-md border px-3 py-2 text-xs", className)}>
      <Icon className="size-4 shrink-0" aria-hidden="true" />
      <span className="min-w-0 flex-1 break-words">{children}</span>
      {action !== undefined && action}
    </div>
  );
}

type ChipTone = "neutral" | "ok" | "accent";

const chipTones: Record<ChipTone, string> = {
  neutral: "border-ink-700 bg-ink-850 text-paper-300",
  ok: "border-jade-500/40 bg-jade-500/10 text-jade-300",
  accent: "border-(--accent) bg-ink-850 text-(--accent)",
};

/** Chip 是一枚小标签：版本信息、文件引用、状态。 */
export function Chip({ tone = "neutral", title, className, children }: { tone?: ChipTone; title?: string; className?: string; children: ReactNode }) {
  return (
    <span
      title={title}
      className={join(
        "inline-flex h-5 min-w-0 max-w-full shrink-0 items-center gap-1 rounded-sm border px-1.5 font-mono text-[11px] leading-none",
        chipTones[tone],
        className,
      )}
    >
      {children}
    </span>
  );
}

export function Spinner({ className }: { className?: string }) {
  return <Loader2 className={join("size-3.5 shrink-0 animate-spin motion-reduce:animate-none", className)} aria-hidden="true" />;
}

export function EmptyState({
  icon: Icon,
  title,
  children,
  action,
}: {
  icon: ComponentType<{ className?: string }>;
  title: string;
  children?: ReactNode;
  action?: ReactNode;
}) {
  return (
    <div className="flex flex-col items-center gap-3 px-6 py-10 text-center">
      <span className="flex size-12 items-center justify-center rounded-lg border border-ink-700 bg-ink-850">
        <Icon className="size-5 text-(--accent)" aria-hidden="true" />
      </span>
      <h2 className="text-lg font-light text-paper-50">{title}</h2>
      {children !== undefined && <div className="max-w-md text-[13px] text-paper-500">{children}</div>}
      {action}
    </div>
  );
}

export function SectionCard({
  title,
  description,
  actions,
  children,
}: {
  title: string;
  description?: string;
  actions?: ReactNode;
  children: ReactNode;
}) {
  return (
    <section className="rounded-lg border border-ink-800 bg-ink-900">
      <header className="flex flex-wrap items-start justify-between gap-3 border-b border-ink-800 px-5 py-3">
        <div className="min-w-0">
          <h2 className="text-sm font-semibold text-paper-50">{title}</h2>
          {description !== undefined && <p className="mt-0.5 text-xs text-paper-500">{description}</p>}
        </div>
        {actions}
      </header>
      <div className="px-5 py-4">{children}</div>
    </section>
  );
}

export function PageHeader({ title, description }: { title: string; description: string }) {
  return (
    <header className="space-y-1">
      <h1 className="text-xl font-light tracking-tight text-paper-50">{title}</h1>
      <p className="max-w-2xl text-[13px] text-paper-500">{description}</p>
    </header>
  );
}
