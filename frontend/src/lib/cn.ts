import { clsx } from "clsx";
import type { ClassValue } from "clsx";
import { twMerge } from "tailwind-merge";

/** cn 合并条件类名并消解 Tailwind 冲突（后写的工具类胜出），避免手写 join 时样式互相覆盖。 */
export function cn(...inputs: ClassValue[]): string {
  return twMerge(clsx(inputs));
}
