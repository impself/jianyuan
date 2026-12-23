import type { ComponentType, ReactNode } from "react";
import { motion } from "framer-motion";

import { cn } from "../lib/cn";

export interface TabItem<K extends string> {
  key: K;
  label: string;
  icon?: ComponentType<{ className?: string }>;
  badge?: ReactNode;
}

export interface TabsProps<K extends string> {
  /** 同一页面内唯一，用于共享滑动底片的 layoutId。 */
  id: string;
  items: readonly TabItem<K>[];
  value: K;
  onChange: (key: K) => void;
  className?: string;
}

/** Tabs：像丝绸一样滑动的分段切换，选中底片用弹簧物理在选项间移动。 */
export function Tabs<K extends string>({ id, items, value, onChange, className }: TabsProps<K>) {
  return (
    <div
      role="tablist"
      className={cn("no-scrollbar flex max-w-full items-center gap-1 overflow-x-auto rounded-full bg-pill p-1", className)}
    >
      {items.map((item) => {
        const active = item.key === value;
        const Icon = item.icon;
        return (
          <button
            key={item.key}
            type="button"
            role="tab"
            aria-selected={active}
            onClick={() => onChange(item.key)}
            className={cn(
              "relative inline-flex h-7 shrink-0 items-center gap-1.5 rounded-full px-3 text-xs transition-colors",
              active ? "font-medium text-fg" : "text-fg-subtle hover:text-fg",
            )}
          >
            {active && (
              <motion.span
                layoutId={`tab-${id}`}
                transition={{ type: "spring", stiffness: 480, damping: 38 }}
                aria-hidden="true"
                className="absolute inset-0 rounded-full bg-accent-soft ring-1 ring-accent-border"
              />
            )}
            <span className="relative z-10 inline-flex items-center gap-1.5">
              {Icon !== undefined && <Icon className="size-3.5 shrink-0" aria-hidden="true" />}
              {item.label}
              {item.badge}
            </span>
          </button>
        );
      })}
    </div>
  );
}
