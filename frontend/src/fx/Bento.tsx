import type { ReactNode } from "react";

import { cn } from "../lib/cn";
import { SpotlightCard } from "./SpotlightCard";

/** BentoGrid：六列便当盒网格，用跨度制造大小节奏。 */
export function BentoGrid({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <div className={cn("grid grid-cols-1 gap-3 md:grid-cols-6 md:auto-rows-[minmax(116px,auto)]", className)}>
      {children}
    </div>
  );
}

const spanClass: Record<number, string> = {
  1: "md:col-span-1",
  2: "md:col-span-2",
  3: "md:col-span-3",
  4: "md:col-span-4",
  6: "md:col-span-6",
};

export interface BentoItemProps {
  span?: 1 | 2 | 3 | 4 | 6;
  children: ReactNode;
  className?: string;
}

/** BentoItem：一块带聚光灯的便当盒卡片。 */
export function BentoItem({ span = 2, children, className }: BentoItemProps) {
  return <SpotlightCard className={cn(spanClass[span], "flex flex-col gap-1.5 p-4", className)}>{children}</SpotlightCard>;
}
