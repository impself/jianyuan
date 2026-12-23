import { motion } from "framer-motion";
import { Liquid } from "liquid-gooey";
import { Code2, ShieldAlert } from "lucide-react";

import { cn } from "../lib/cn";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";

const items = [
  { key: "coding", label: "编码", icon: Code2 },
  { key: "audit", label: "审计", icon: ShieldAlert },
] as const;

/**
 * CoreSwitch：双核切换胶囊 —— 像拨动战机红警拨杆。
 * 选中底片是一滴液态玻璃：切换时先粘连拉长、甩出尾滴，再弹回目标位置；
 * 中文文字始终走真实 DOM，绝不被液态滤镜糊掉。
 *
 * 两个必须记住的坑：
 * 1. Liquid 根节点用内联样式写死 position:relative，会盖掉 absolute 类，
 *    尺寸必须由外层绝对定位容器撑出来、再让 Liquid 铺满它，否则整层塌成 0×0。
 * 2. 底片自带内核色背景：液态层只负责甩尾滴，底片本体不依赖它也清晰可读。
 */
export function CoreSwitch({ className }: { className?: string }) {
  const nav = useWorkspaceStore((store) => store.nav);
  const setNav = useWorkspaceStore((store) => store.setNav);
  const audit = nav === "audit";

  return (
    <div
      role="tablist"
      aria-label="项目工作模式"
      className={cn("no-drag relative flex items-center gap-0.5 rounded-full bg-pill p-0.5", className)}
    >
      <div className="pointer-events-none absolute inset-0.5">
        <Liquid fill="var(--prism-accent)" blur={7} contrast={18} className="h-full w-full">
          <Liquid.Item effect="move" move={{ springiness: 0.62, wobble: 0.4, trail: 0.5 }}>
            <motion.span
              initial={false}
              animate={{ x: audit ? "100%" : "0%" }}
              transition={{ type: "spring", stiffness: 420, damping: 32 }}
              className="absolute top-0 bottom-0 left-0 w-1/2 rounded-full bg-accent"
            />
          </Liquid.Item>
        </Liquid>
      </div>

      {items.map((item) => {
        const Icon = item.icon;
        const active = nav === item.key;
        return (
          <button
            key={item.key}
            type="button"
            role="tab"
            aria-selected={active}
            onClick={() => setNav(item.key)}
            className={cn(
              "relative z-10 inline-flex h-6 w-16 items-center justify-center gap-1 rounded-full text-xs transition-colors",
              active ? "font-semibold text-accent-fg" : "text-fg-subtle hover:text-fg",
            )}
          >
            <Icon className="size-3 shrink-0" aria-hidden="true" />
            {item.label}
          </button>
        );
      })}
    </div>
  );
}
