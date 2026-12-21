import type { ButtonHTMLAttributes, ComponentType, ReactNode } from "react";
import { AlertTriangle, CircleCheck, Info, Loader2 } from "lucide-react";

/** join 把非空的类名片段拼起来，避免无意义依赖。 */
export function join(...parts: (string | false | null | undefined)[]): string {
  return parts.filter(Boolean).join(" ");
}

type ButtonVariant = "primary" | "secondary" | "ghost" | "warn" | "danger";
type ButtonSize = "default" | "small" | "icon";

const buttonVariants: Record<ButtonVariant, string> = {
  primary:
    "bg-accent font-medium text-accent-fg shadow-[inset_0_1px_0_rgba(255,255,255,0.22),0_2px_10px_-3px_var(--prism-accent)] hover:bg-accent-hover",
  secondary:
    "border border-line-strong bg-pill text-fg shadow-[var(--prism-specular)] hover:bg-hover",
  ghost: "text-fg-subtle hover:bg-hover hover:text-fg",
  warn: "border border-warn/35 bg-warn-soft font-medium text-warn hover:bg-warn/20",
  danger: "border border-bad/35 bg-bad-soft font-medium text-bad hover:bg-bad/20",
};

const buttonSizes: Record<ButtonSize, string> = {
  default: "h-8 px-3.5 text-[13px]",
  small: "h-7 px-2.5 text-xs",
  icon: "size-7 justify-center",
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
        "inline-flex shrink-0 items-center gap-1.5 rounded-[8px] transition-all duration-150 motion-reduce:transition-none",
        "disabled:cursor-not-allowed disabled:opacity-40",
        buttonVariants[variant],
        buttonSizes[size],
        className,
      )}
      {...props}
    />
  );
}

export const fieldLook =
  "w-full rounded-[8px] border border-line bg-pill text-fg outline-none transition-colors duration-150 motion-reduce:transition-none placeholder:text-fg-ghost hover:border-line-strong focus:border-accent-border focus:bg-card disabled:cursor-not-allowed disabled:opacity-40";

export const fieldClass = join(fieldLook, "h-9 px-3 text-[13px]");
export const monoFieldClass = join(fieldLook, "h-9 px-3 font-mono text-xs leading-5");
export const monoAreaClass = join(fieldLook, "px-3 py-2 font-mono text-xs leading-5");

export function Field({ label, htmlFor, hint, children }: { label: string; htmlFor: string; hint?: string; children: ReactNode }) {
  return (
    <div className="space-y-1.5">
      <label htmlFor={htmlFor} className="block text-[13px] font-medium text-fg">
        {label}
      </label>
      {children}
      {hint !== undefined && <p className="text-xs text-fg-faint">{hint}</p>}
    </div>
  );
}

type BannerTone = "info" | "ok" | "warn" | "bad";

const bannerTones: Record<BannerTone, { icon: ComponentType<{ className?: string }>; className: string }> = {
  info: { icon: Info, className: "border-line bg-card text-fg-subtle" },
  ok: { icon: CircleCheck, className: "border-ok/30 bg-ok-soft text-ok" },
  warn: { icon: AlertTriangle, className: "border-warn/30 bg-warn-soft text-warn" },
  bad: { icon: AlertTriangle, className: "border-bad/35 bg-bad-soft text-bad" },
};

export function Banner({ tone = "info", action, children }: { tone?: BannerTone; action?: ReactNode; children: ReactNode }) {
  const { icon: Icon, className } = bannerTones[tone];
  return (
    <div
      role={tone === "bad" ? "alert" : "status"}
      className={join("flex items-center gap-2.5 rounded-[10px] border px-3.5 py-2 text-[13px]", className)}
    >
      <Icon className="size-4 shrink-0" aria-hidden="true" />
      <span className="min-w-0 flex-1 break-words">{children}</span>
      {action !== undefined && action}
    </div>
  );
}

type ChipTone = "neutral" | "ok" | "warn" | "bad" | "accent";

const chipTones: Record<ChipTone, string> = {
  neutral: "bg-pill text-fg-subtle",
  ok: "bg-ok-soft text-ok",
  warn: "bg-warn-soft text-warn",
  bad: "bg-bad-soft text-bad",
  accent: "bg-accent-soft text-accent",
};

/** Chip 是一枚柔和无硬框胶囊微标（对齐 Obsidian Prism）。 */
export function Chip({ tone = "neutral", title, className, children }: { tone?: ChipTone; title?: string; className?: string; children: ReactNode }) {
  return (
    <span
      title={title}
      className={join(
        "inline-flex h-5 min-w-0 max-w-full shrink-0 items-center gap-1 rounded-full px-2 font-mono text-[11px] leading-none tabular-nums",
        chipTones[tone],
        className,
      )}
    >
      {children}
    </span>
  );
}

export function Pill({ title, className, children }: { title?: string; className?: string; children: ReactNode }) {
  return (
    <span
      title={title}
      className={join(
        "inline-flex h-6 min-w-0 max-w-full items-center gap-1.5 rounded-full border border-line bg-pill px-2.5 text-xs text-fg-subtle",
        className,
      )}
    >
      {children}
    </span>
  );
}

export function Kbd({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <kbd
      className={join(
        "inline-flex h-[18px] min-w-[18px] items-center justify-center rounded-[5px] border border-line bg-pill px-1 font-mono text-[10px] leading-none text-fg-faint",
        className,
      )}
    >
      {children}
    </kbd>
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
      <span className="prism-surface flex size-11 items-center justify-center rounded-[12px] border border-line">
        <Icon className="size-5 text-accent" aria-hidden="true" />
      </span>
      <h2 className="text-[15px] font-semibold text-fg">{title}</h2>
      {children !== undefined && <div className="max-w-md text-[13px] text-fg-subtle">{children}</div>}
      {action}
    </div>
  );
}

/** SectionCard 采用 Obsidian Prism 的光学微浮卡片：1px 内高光 + 极柔和环境阴影。 */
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
    <section className="prism-surface overflow-hidden rounded-[12px] border border-line">
      <header className="flex items-start justify-between gap-4 border-b border-line px-5 py-3.5">
        <div className="min-w-0 flex-1">
          <h2 className="text-[13.5px] font-semibold text-fg">{title}</h2>
          {description !== undefined && <p className="mt-0.5 text-xs text-fg-faint">{description}</p>}
        </div>
        {actions !== undefined && <div className="flex shrink-0 items-center gap-2">{actions}</div>}
      </header>
      <div className="px-5 py-4">{children}</div>
    </section>
  );
}

export function PageHeader({ title, description }: { title: string; description: string }) {
  return (
    <header className="space-y-1.5 pb-1">
      <h1 className="text-lg font-semibold tracking-tight text-fg">{title}</h1>
      <p className="max-w-2xl text-[13px] text-fg-subtle">{description}</p>
    </header>
  );
}
