import { useEffect, useState } from "react";
import type { ReactNode } from "react";
import { ArrowLeft, ChevronRight, X } from "lucide-react";
import { Drawer } from "vaul";

export interface DrawerStep {
  key: string;
  title: string;
  /** drill 传入下一级的 key，内容自己决定何时下钻。 */
  content: (drill: (key: string) => void) => ReactNode;
}

export interface FamilyDrawerProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  title: string;
  steps: readonly DrawerStep[];
}

/**
 * FamilyDrawer：Apple 级多级丝滑抽屉（基于 vaul）。
 * 在「概览 → 源码与污点链 → 盲复核对比 → 补丁判据」之间顺滑钻取，
 * 面包屑随时可回退，关闭时自动回到第一级。
 */
export function FamilyDrawer({ open, onOpenChange, title, steps }: FamilyDrawerProps) {
  const [index, setIndex] = useState(0);

  useEffect(() => {
    if (open) setIndex(0);
  }, [open]);

  const step = steps[index] ?? steps[0];
  const drill = (key: string): void => {
    const next = steps.findIndex((item) => item.key === key);
    if (next >= 0) setIndex(next);
  };

  return (
    <Drawer.Root open={open} onOpenChange={onOpenChange} direction="right">
      <Drawer.Portal>
        <Drawer.Overlay className="fixed inset-0 z-40 bg-[var(--overlay-bg)]" />
        <Drawer.Content className="prism-popover fixed inset-y-0 right-0 z-50 flex w-[min(600px,94vw)] flex-col border-l border-line-strong outline-none">
          <header className="flex shrink-0 items-center gap-2 border-b border-line px-4 py-3">
            {index > 0 && (
              <button
                type="button"
                onClick={() => setIndex((current) => Math.max(0, current - 1))}
                aria-label="返回上一级"
                className="flex size-6 items-center justify-center rounded-[7px] text-fg-subtle transition-colors hover:bg-hover hover:text-fg"
              >
                <ArrowLeft className="size-3.5" aria-hidden="true" />
              </button>
            )}
            <Drawer.Title className="truncate text-[13.5px] font-semibold text-fg">
              {step?.title ?? title}
            </Drawer.Title>
            <Drawer.Description className="sr-only">{title}</Drawer.Description>
            <button
              type="button"
              onClick={() => onOpenChange(false)}
              aria-label="关闭抽屉"
              className="ml-auto flex size-6 items-center justify-center rounded-[7px] text-fg-subtle transition-colors hover:bg-hover hover:text-fg"
            >
              <X className="size-3.5" aria-hidden="true" />
            </button>
          </header>

          {steps.length > 1 && (
            <nav aria-label="抽屉层级" className="flex shrink-0 items-center gap-1 border-b border-line px-4 py-2 text-[11px]">
              {steps.slice(0, index + 1).map((item, position) => (
                <span key={item.key} className="flex items-center gap-1">
                  {position > 0 && <ChevronRight className="size-3 text-fg-ghost" aria-hidden="true" />}
                  <button
                    type="button"
                    onClick={() => setIndex(position)}
                    className={
                      position === index ? "font-medium text-accent" : "text-fg-faint transition-colors hover:text-fg"
                    }
                  >
                    {item.title}
                  </button>
                </span>
              ))}
            </nav>
          )}

          <div className="min-h-0 flex-1 overflow-y-auto px-4 py-3">{step?.content(drill)}</div>
        </Drawer.Content>
      </Drawer.Portal>
    </Drawer.Root>
  );
}
