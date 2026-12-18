import { create } from "zustand";

import { ProjectService } from "../../bindings/yuanjian/internal/app";
import { describeError } from "../lib/errors";
import { useWorkspaceStore } from "./useWorkspaceStore";

/** paneWidth 是右侧工作区的宽度范围与默认值；窄窗口里工作区整个收起，留给对话区。 */
const paneWidth = { min: 320, max: 760, default: 480 };

interface Preview {
  content: string;
  truncated: boolean;
  /** 被工作区规则拒绝时的稳定代码；读到内容时是空串。 */
  code: string;
}

interface LayoutState {
  sidebarOpen: boolean;
  workOpen: boolean;
  /** wide 报告窗口是否宽到放得下右侧工作区；窄窗口里它整个收起，不管 workOpen 是什么，放宽后恢复用户的选择。 */
  wide: boolean;
  workWidth: number;
  /** tabs 是工作区里打开的标签页（文件路径），active 是当前显示的那一个；previews 里 null 表示还在读。 */
  tabs: string[];
  active: string | null;
  /** line 是打开文件时顺带指定的行号（例如从阅档记录点进来），0 表示不定位。 */
  line: number;
  previews: Record<string, Preview | null>;
  setSidebarOpen(open: boolean): void;
  setWorkOpen(open: boolean): void;
  setWorkWidth(width: number): void;
  openFile(path: string, line?: number): void;
  closeFile(path: string): void;
  showFile(path: string): void;
}

const emptyPanes = { tabs: [], active: null, line: 0, previews: {} };

/** useLayoutStore 管外壳的布局状态与右侧工作区打开的文件。全是界面状态，不落盘。 */
export const useLayoutStore = create<LayoutState>()((set, get) => {
  const media = window.matchMedia("(min-width: 1100px)");
  media.addEventListener("change", () => set({ wide: media.matches }));

  // 换了项目或重新扫描出版本：上一个版本打开的文件内容不能再冒充当前内容，标签页与预览全部清空。
  useWorkspaceStore.subscribe((state, previous) => {
    if (state.project?.ProjectID !== previous.project?.ProjectID || state.revision?.RevisionID !== previous.revision?.RevisionID) {
      set(emptyPanes);
    }
  });

  const refused = (code: string): Preview => ({ content: "", truncated: false, code });
  const store = (path: string, preview: Preview | null): void => {
    set((state) => ({ previews: { ...state.previews, [path]: preview } }));
  };

  // read 从后端读一个文件。期间换了项目或版本，读回来的内容就作废。
  const read = async (path: string): Promise<void> => {
    const { project, revision } = useWorkspaceStore.getState();
    if (project === null || revision === null) {
      store(path, refused("unavailable"));
      return;
    }
    const stale = (): boolean => {
      const now = useWorkspaceStore.getState();
      return now.project?.ProjectID !== project.ProjectID || now.revision?.RevisionID !== revision.RevisionID;
    };
    let preview: Preview;
    try {
      const file = await ProjectService.ReadFile(project.ProjectID, path);
      preview = file === null ? refused("unavailable") : { content: file.content, truncated: file.truncated, code: file.code };
    } catch (error) {
      preview = refused("unavailable");
      if (!stale()) {
        useWorkspaceStore.setState({ error: "读取文件失败：" + describeError(error) });
      }
    }
    if (!stale()) {
      store(path, preview);
    }
  };

  return {
    sidebarOpen: true,
    workOpen: media.matches,
    wide: media.matches,
    workWidth: paneWidth.default,
    ...emptyPanes,

    setSidebarOpen: (open) => set({ sidebarOpen: open }),

    setWorkOpen: (open) => set({ workOpen: open }),

    setWorkWidth: (width) => set({ workWidth: Math.min(paneWidth.max, Math.max(paneWidth.min, width)) }),

    // openFile 打开（或切换到）一个文件：标签页立刻出现，内容读回来后再填进去。
    openFile: (path, line = 0) => {
      const known = get().previews[path] !== undefined;
      set((state) => ({
        workOpen: true,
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

    showFile: (path) => set({ active: path, line: 0 }),
  };
});
