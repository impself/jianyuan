import { useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";

export type Core = "build" | "hunt";
export type Scheme = "dark" | "light";

/** useCore 返回当前双核身份：审计页为 hunt（琥珀朱砂），其余页面为 build（冰青钴蓝）。 */
export function useCore(): Core {
  const nav = useWorkspaceStore((store) => store.nav);
  return nav === "audit" ? "hunt" : "build";
}

export function useScheme(): Scheme {
  return useLayoutStore((store) => store.resolvedTheme);
}

/** 各内核在两种明暗方案下的墨色：统一采用冷静蓝色系，避免双模式撞色割裂。 */
export const coreInk: Record<Core, Record<Scheme, string>> = {
  build: { dark: "#5cc8ff", light: "#0b6fd6" },
  hunt: { dark: "#5cc8ff", light: "#0b6fd6" },
};

export function useInk(): string {
  const core = useCore();
  const scheme = useScheme();
  return coreInk[core][scheme];
}
