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
/** Obsidian Prism 经典四色光学色板 */
export type PaletteKey = "obsidian" | "warm" | "crystal" | "alabaster";
export type InspectorTab = "files" | "tool" | "diff" | "log" | "artifact";

const themeKey = "yuanjian:theme";
const paletteKey = "yuanjian:palette";
const layoutKey = "yuanjian:layout:v1";

export const paletteMeta: Record<PaletteKey, { label: string; tone: ResolvedTheme; swatch: string; ring: string }> = {
  obsidian: { label: "深空黑曜", tone: "dark", swatch: "#0e0e11", ring: "#60a5fa" },
  warm: { label: "暖炭玄岩", tone: "dark", swatch: "#171412", ring: "#e08a58" },
  crystal: { label: "白昼冷晶", tone: "light", swatch: "#f4f7fb", ring: "#2563eb" },
  alabaster: { label: "暖白画册", tone: "light", swatch: "#f8f5ef", ring: "#c96a3a" },
};

const paletteThemeColors: Record<PaletteKey, string> = {
  obsidian: "#0e0e11",
  warm: "#171412",
  crystal: "#f4f7fb",
  alabaster: "#f8f5ef",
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

function readThemePref(): ThemePref {
  try {
    const raw = localStorage.getItem(themeKey);
    return raw === "light" || raw === "dark" || raw === "system" ? raw : "dark";
  } catch {
    return "dark";
  }
}

function readPalette(themePref: ThemePref, systemDark: boolean): PaletteKey {
  try {
    const raw = localStorage.getItem(paletteKey);
    if (raw === "obsidian" || raw === "warm" || raw === "crystal" || raw === "alabaster") {
      return raw;
    }
  } catch {
    // 忽略
  }
  const dark = themePref === "dark" || (themePref === "system" && systemDark);
  return dark ? "obsidian" : "crystal";
}

function applyPaletteDOM(palette: PaletteKey): void {
  const resolved = paletteMeta[palette].tone;
  document.documentElement.dataset.palette = palette;
  document.documentElement.dataset.theme = resolved;
  const meta = document.querySelector('meta[name="theme-color"]');
  if (meta) {
    meta.setAttribute("content", paletteThemeColors[palette]);
  }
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
  palette: PaletteKey;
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
  setPalette(palette: PaletteKey): void;
  cycleTheme(): void;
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

/** useLayoutStore 管外壳布局、Obsidian Prism 四套光学色板、隐私脱敏、按项目持久化宽度与右侧多标签检查器。 */
export const useLayoutStore = create<LayoutState>()((set, get) => {
  const saved = readPersistedLayout();
  const wideMedia = window.matchMedia("(min-width: 1100px)");
  const colorMedia = window.matchMedia("(prefers-color-scheme: dark)");

  const initialTheme = readThemePref();
  const initialPalette = readPalette(initialTheme, colorMedia.matches);
  applyPaletteDOM(initialPalette);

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
    if (get().theme === "system") {
      const nextPalette: PaletteKey = colorMedia.matches ? "obsidian" : "crystal";
      applyPaletteDOM(nextPalette);
      set({ palette: nextPalette, resolvedTheme: paletteMeta[nextPalette].tone });
    }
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
    palette: initialPalette,
    resolvedTheme: paletteMeta[initialPalette].tone,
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
      const current = get().palette;
      const targetDark = pref === "dark" || (pref === "system" && colorMedia.matches);
      const nextPalette: PaletteKey = targetDark
        ? current === "warm" ? "warm" : "obsidian"
        : current === "alabaster" ? "alabaster" : "crystal";
      try {
        localStorage.setItem(themeKey, pref);
        localStorage.setItem(paletteKey, nextPalette);
      } catch {
        // 忽略受限存储
      }
      applyPaletteDOM(nextPalette);
      set({ theme: pref, palette: nextPalette, resolvedTheme: paletteMeta[nextPalette].tone });
    },

    setPalette: (nextPalette) => {
      const tone = paletteMeta[nextPalette].tone;
      try {
        localStorage.setItem(paletteKey, nextPalette);
        localStorage.setItem(themeKey, tone);
      } catch {
        // 忽略受限存储
      }
      applyPaletteDOM(nextPalette);
      set({ palette: nextPalette, theme: tone, resolvedTheme: tone });
    },

    cycleTheme: () => {
      const order: readonly PaletteKey[] = ["obsidian", "warm", "crystal", "alabaster"];
      const next = order[(order.indexOf(get().palette) + 1) % order.length] ?? "obsidian";
      get().setPalette(next);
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
