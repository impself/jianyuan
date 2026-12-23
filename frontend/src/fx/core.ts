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

/** 各内核在两种明暗方案下的墨色：给画布类动效（光球、头像、金属）染色用。 */
export const coreInk: Record<Core, Record<Scheme, string>> = {
  build: { dark: "#5cc8ff", light: "#0b6fd6" },
  hunt: { dark: "#ff9f43", light: "#c2410c" },
};

export function useInk(): string {
  const core = useCore();
  const scheme = useScheme();
  return coreInk[core][scheme];
}
