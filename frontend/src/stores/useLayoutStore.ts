import { create } from "zustand";

import { ProjectService } from "../../bindings/yuanjian/internal/app";
import { describeError } from "../lib/errors";
import type { ToolTrace } from "../lib/turns";
import { useWorkspaceStore } from "./useWorkspaceStore";

/** 布局宽度约束：左侧栏与右侧检查器均支持拖拽调整并持久化。 */
export const sidebarBounds = { min: 212, max: 340, default: 244 };
export const workBounds = { min: 320, max: 760, default: 468 };

export type ThemePref = "system" | "light" | "dark";
export type ResolvedTheme = "light" | "dark";
/** 双核身份色：编码工作台用 build（冰青钴蓝），安全审计用 hunt（琥珀朱砂）。 */
export type CoreKey = "build" | "hunt";
export type InspectorTab = "files" | "tool" | "diff" | "log" | "artifact";

const themeKey = "yuanjian:theme";
/** 旧版四色板键：仅用于迁移历史偏好，读取后即可忽略。 */
const legacyPaletteKey = "yuanjian:palette";
const layoutKey = "yuanjian:layout:v1";

export const schemeMeta: Record<ResolvedTheme, { label: string; swatch: string; ring: string; themeColor: string }> = {
  dark: { label: "深空黑曜", swatch: "#0a0c12", ring: "#5cc8ff", themeColor: "#0a0c12" },
  light: { label: "白昼琉璃", swatch: "#f5f9ff", ring: "#0b6fd6", themeColor: "#f5f9ff" },
};

interface PersistedLayout {
  sidebarOpen?: boolean;
  sidebarWidth?: number;
  workOpen?: boolean;
  defaultWorkWidth?: number;
  projectWorkWidths?: Record<string, number>;
  inspectorPinned?: boolean;
  privacyMode?: boolean;
}

function readPersistedLayout(): PersistedLayout {
  try {
    const raw = localStorage.getItem(layoutKey);
    if (!raw) return {};
    const parsed: unknown = JSON.parse(raw);
    return typeof parsed === "object" && parsed !== null ? (parsed as PersistedLayout) : {};
  } catch {
    return {};
  }
}

function writePersistedLayout(next: PersistedLayout): void {
  try {
    localStorage.setItem(layoutKey, JSON.stringify(next));
  } catch {
    // 忽略受限存储写入失败
  }
}

/**
 * 读取主题偏好；没有新键时沿用旧色板推导出的明暗，避免老用户升级后跳色。
 * 全新安装默认深空黑曜（产品主视觉），想跟随系统可在设置里选「自动」。
 */
function readThemePref(): ThemePref {
  try {
    const raw = localStorage.getItem(themeKey);
    if (raw === "light" || raw === "dark" || raw === "system") return raw;
    const legacy = localStorage.getItem(legacyPaletteKey);
    if (legacy === "crystal" || legacy === "alabaster") return "light";
    if (legacy === "obsidian" || legacy === "warm") return "dark";
  } catch {
    // 忽略受限存储
  }
  return "dark";
}

function resolveScheme(pref: ThemePref, systemDark: boolean): ResolvedTheme {
  return pref === "system" ? (systemDark ? "dark" : "light") : pref;
}

function applySchemeDOM(scheme: ResolvedTheme): void {
  const root = document.documentElement;
  root.dataset.scheme = scheme;
  // data-theme 同时给 thinking-orbs 等按 Tailwind 约定探测明暗的动效库用
  root.dataset.theme = scheme;
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) {
    meta.setAttribute("content", schemeMeta[scheme].themeColor);
  }
}

/** 把双核身份色写到根节点：整站光晕、焦点色与选中底片随之流转。 */
export function applyCoreDOM(core: CoreKey): void {
  document.documentElement.dataset.core = core;
}

function clamp(value: number, min: number, max: number): number {
  return Math.min(max, Math.max(min, Math.round(value)));
}

interface Preview {
  content: string;
  truncated: boolean;
  code: string;
}

interface LayoutState {
  theme: ThemePref;
  resolvedTheme: ResolvedTheme;
  privacyMode: boolean;
  commandOpen: boolean;

  sidebarOpen: boolean;
  sidebarWidth: number;
  workOpen: boolean;
  wide: boolean;
  workWidth: number;
  projectWorkWidths: Record<string, number>;

  inspectorTab: InspectorTab;
  inspectorPinned: boolean;
  diffVersion: number;
  terminalOpen: boolean;
  selectedTool: ToolTrace | null;

  tabs: string[];
  active: string | null;
  line: number;
  previews: Record<string, Preview | null>;

  setTheme(pref: ThemePref): void;
  toggleScheme(): void;
  togglePrivacyMode(): void;
  setCommandOpen(open: boolean): void;
  setSidebarOpen(open: boolean): void;
  setSidebarWidth(width: number): void;
  setWorkOpen(open: boolean): void;
  setWorkWidth(width: number): void;
  setInspectorTab(tab: InspectorTab): void;
  setInspectorPinned(pinned: boolean): void;
  setTerminalOpen(open: boolean): void;
  openToolTrace(trace: ToolTrace): void;

  openFile(path: string, line?: number): void;
  closeFile(path: string): void;
  showFile(path: string): void;
  invalidatePreviews(paths: readonly string[]): void;
}

const emptyPanes = {
  tabs: [] as string[],
  active: null as string | null,
  line: 0,
  previews: {} as Record<string, Preview | null>,
  selectedTool: null as ToolTrace | null,
};

/** useLayoutStore 管外壳布局、明暗方案、隐私脱敏、按项目持久化宽度与右侧多标签检查器。 */
export const useLayoutStore = create<LayoutState>()((set, get) => {
  const saved = readPersistedLayout();
  const wideMedia = window.matchMedia("(min-width: 1100px)");
  const colorMedia = window.matchMedia("(prefers-color-scheme: dark)");

  const initialTheme = readThemePref();
  const initialScheme = resolveScheme(initialTheme, colorMedia.matches);
  applySchemeDOM(initialScheme);

  const persist = (): void => {
    const state = get();
    writePersistedLayout({
      sidebarOpen: state.sidebarOpen,
      sidebarWidth: state.sidebarWidth,
      workOpen: state.workOpen,
      defaultWorkWidth: state.workWidth,
      projectWorkWidths: state.projectWorkWidths,
      inspectorPinned: state.inspectorPinned,
      privacyMode: state.privacyMode,
    });
  };

  wideMedia.addEventListener("change", () => set({ wide: wideMedia.matches }));
  colorMedia.addEventListener("change", () => {
    if (get().theme !== "system") return;
    const next = resolveScheme("system", colorMedia.matches);
    applySchemeDOM(next);
    set({ resolvedTheme: next });
  });

  useWorkspaceStore.subscribe((state, previous) => {
    if (state.approvalEpoch !== previous.approvalEpoch) {
      set((cur) => ({ workOpen: true, inspectorTab: "diff", diffVersion: cur.diffVersion + 1 }));
    }
    const projectChanged = state.project?.ProjectID !== previous.project?.ProjectID;
    const revisionChanged = state.revision?.RevisionID !== previous.revision?.RevisionID;
    if (!projectChanged && !revisionChanged && state.browseEpoch === previous.browseEpoch) return;

    const current = get();
    const projectID = state.project?.ProjectID;
    const nextWidth =
      projectID !== undefined && current.projectWorkWidths[projectID] !== undefined
        ? clamp(current.projectWorkWidths[projectID], workBounds.min, workBounds.max)
        : current.workWidth;

    set({
      ...emptyPanes,
      workWidth: nextWidth,
      inspectorTab: current.inspectorPinned ? current.inspectorTab : "files",
    });
  });

  const refused = (code: string): Preview => ({ content: "", truncated: false, code });
  const storePreview = (path: string, preview: Preview | null): void => {
    set((state) => ({ previews: { ...state.previews, [path]: preview } }));
  };

  const read = async (path: string): Promise<void> => {
    const selection = useWorkspaceStore.getState();
    const projectID = selection.project?.ProjectID;
    if (projectID === undefined) {
      storePreview(path, refused("unavailable"));
      return;
    }
    const stale = (): boolean => {
      const now = useWorkspaceStore.getState();
      return now.browseEpoch !== selection.browseEpoch || now.revision?.RevisionID !== selection.revision?.RevisionID;
    };
    let preview: Preview;
    try {
      const file = await ProjectService.ReadFile(projectID, path);
      preview = file === null ? refused("unavailable") : { content: file.content, truncated: file.truncated, code: file.code };
    } catch (error) {
      preview = refused("unavailable");
      if (!stale()) {
        useWorkspaceStore.setState({ error: "读取文件失败：" + describeError(error) });
      }
    }
    if (!stale()) {
      storePreview(path, preview);
    }
  };

  return {
    theme: initialTheme,
    resolvedTheme: initialScheme,
    privacyMode: saved.privacyMode ?? false,
    commandOpen: false,

    sidebarOpen: saved.sidebarOpen ?? true,
    sidebarWidth: clamp(saved.sidebarWidth ?? sidebarBounds.default, sidebarBounds.min, sidebarBounds.max),
    workOpen: saved.workOpen ?? wideMedia.matches,
    wide: wideMedia.matches,
    workWidth: clamp(saved.defaultWorkWidth ?? workBounds.default, workBounds.min, workBounds.max),
    projectWorkWidths: saved.projectWorkWidths ?? {},

    inspectorTab: "files",
    inspectorPinned: saved.inspectorPinned ?? false,
    diffVersion: 0,
    terminalOpen: false,
    ...emptyPanes,

    setTheme: (pref) => {
      const next = resolveScheme(pref, colorMedia.matches);
      try {
        localStorage.setItem(themeKey, pref);
      } catch {
        // 忽略受限存储
      }
      applySchemeDOM(next);
      set({ theme: pref, resolvedTheme: next });
    },

    toggleScheme: () => {
      get().setTheme(get().resolvedTheme === "dark" ? "light" : "dark");
    },

    togglePrivacyMode: () => {
      set((state) => ({ privacyMode: !state.privacyMode }));
      persist();
    },

    setCommandOpen: (open) => set({ commandOpen: open }),

    setSidebarOpen: (open) => {
      set({ sidebarOpen: open });
      persist();
    },

    setSidebarWidth: (width) => {
      const next = clamp(width, sidebarBounds.min, sidebarBounds.max);
      if (next === get().sidebarWidth) return;
      set({ sidebarWidth: next });
      persist();
    },

    setWorkOpen: (open) => {
      set({ workOpen: open });
      persist();
    },

    setWorkWidth: (width) => {
      const nextWidth = clamp(width, workBounds.min, workBounds.max);
      const projectID = useWorkspaceStore.getState().project?.ProjectID;
      const prevProjectWidth = projectID ? get().projectWorkWidths[projectID] : undefined;
      if (nextWidth === get().workWidth && (projectID === undefined || nextWidth === prevProjectWidth)) return;
      set((state) => ({
        workWidth: nextWidth,
        projectWorkWidths: projectID ? { ...state.projectWorkWidths, [projectID]: nextWidth } : state.projectWorkWidths,
      }));
      persist();
    },

    setInspectorTab: (tab) => set({ inspectorTab: tab, workOpen: true }),

    setInspectorPinned: (pinned) => {
      set({ inspectorPinned: pinned });
      persist();
    },

    setTerminalOpen: (open) => set({ terminalOpen: open }),

    openToolTrace: (trace) => set({ workOpen: true, inspectorTab: "tool", selectedTool: trace }),

    openFile: (path, line = 0) => {
      const known = get().previews[path] !== undefined;
      set((state) => ({
        workOpen: true,
        inspectorTab: "files",
        tabs: state.tabs.includes(path) ? state.tabs : [...state.tabs, path],
        active: path,
        line,
        previews: known ? state.previews : { ...state.previews, [path]: null },
      }));
      if (!known) {
        void read(path);
      }
    },

    closeFile: (path) =>
      set((state) => {
        const tabs = state.tabs.filter((tab) => tab !== path);
        const previews = { ...state.previews };
        delete previews[path];
        return {
          tabs,
          previews,
          active: state.active === path ? (tabs.at(-1) ?? null) : state.active,
          line: state.active === path ? 0 : state.line,
        };
      }),

    showFile: (path) => set({ inspectorTab: "files", active: path, line: 0 }),

    invalidatePreviews: (paths) =>
      set((state) => {
        const previews = { ...state.previews };
        for (const path of paths) {
          delete previews[path];
        }
        return { previews };
      }),
  };
});
