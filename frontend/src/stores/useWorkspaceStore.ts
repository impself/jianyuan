import { create } from "zustand";

import { ShellService } from "../../bindings/yuanjian/cmd/yuanjian";
import { ChatService, ProjectService, SettingsService } from "../../bindings/yuanjian/internal/app";
import type { ChatTurn, ModelConfig, ModelUsage } from "../../bindings/yuanjian/internal/app";
import type { Project, Revision } from "../../bindings/yuanjian/internal/store";
import { describeError, sendFailure } from "../lib/errors";
import { streamTaskEvents } from "../lib/events";
import type { TaskEvent } from "../lib/events";
import { followTask } from "../lib/follow";

/** Mode 是两个平等的主视图：编码与审计各自拥有独立的 Pi 会话、草稿与历史。 */
export type Mode = "coding" | "audit";
export type NavKey = "projects" | "coding" | "audit" | "tasks" | "settings";

const allModes: readonly Mode[] = ["coding", "audit"];

/** draftSaveDelay 是输入停止多久后把草稿写回后端；切换视图不会触发写入。 */
const draftSaveDelay = 400;

interface Notice {
  text: string;
  /** 提示里可以一键跳转的页面；没有可跳转动作时为 null。 */
  action: NavKey | null;
}

interface ModeState {
  sessionID: string | null;
  draft: string;
  turns: ChatTurn[];
  sending: boolean;
  activeTaskID: string | null;
  notice: Notice | null;
  error: string | null;
}

function emptyMode(): ModeState {
  return { sessionID: null, draft: "", turns: [], sending: false, activeTaskID: null, notice: null, error: null };
}

interface WorkspaceState {
  ready: boolean;
  version: string;
  eventURL: string;
  token: string;
  nav: NavKey;
  /** lastMode 是最近待过的对话模式：在设置页或工作区里点“引用到对话”时，文件插进这一侧的草稿。 */
  lastMode: Mode;
  busy: boolean;
  error: string | null;
  project: Project | null;
  revision: Revision | null;
  files: string[];
  recent: Project[];
  modes: Record<Mode, ModeState>;
  modelConfig: ModelConfig;
  providers: string[];
  usage: ModelUsage[];

  init(): Promise<void>;
  setNav(nav: NavKey): void;
  dismissError(): void;
  openFolder(): Promise<void>;
  openPath(path: string): Promise<void>;
  refreshRevision(): Promise<void>;
  updateScope(allowed: string[], denied: string[]): Promise<void>;
    setDraft(mode: Mode, text: string): void;
    flushAllDrafts(): Promise<void>;
  insertMention(mode: Mode, start: number, end: number, path: string): void;
  appendMention(mode: Mode, path: string): void;
  send(mode: Mode): Promise<void>;
  cancel(mode: Mode): Promise<void>;
  saveModelConfig(config: ModelConfig): Promise<void>;
  saveProviderKey(provider: string, apiKey: string): Promise<void>;
  refreshUsage(): Promise<void>;
}

const emptyModelConfig: ModelConfig = { Provider: "", BaseURL: "", Model: "", API: "anthropic-messages" };

/** isModelUsable 报告当前配置能不能真的发出请求：模型、基址齐全，且对应供应商存了密钥。 */
export function isModelUsable(config: ModelConfig, providers: readonly string[]): boolean {
  return config.Model.trim() !== "" && config.BaseURL.trim() !== "" && providers.includes(config.Provider);
}

/** toProjects 丢掉后端可能返回的空占位，只把真实项目交给界面。 */
function toProjects(items: (Project | null)[] | null): Project[] {
  return (items ?? []).filter((item): item is Project => item !== null);
}

function maxSeq(turn: ChatTurn | undefined): number {
  return (turn?.events ?? []).reduce((max, event) => Math.max(max, event.seq), 0);
}

export const useWorkspaceStore = create<WorkspaceState>()((set, get) => {
  // 事件流与草稿定时器是运行时资源，不放进可订阅状态。
  const streams = new Map<Mode, AbortController>();
  const draftTimers = new Map<Mode, ReturnType<typeof setTimeout>>();
  const savedDrafts = new Map<Mode, string>();
  let booting: Promise<void> | null = null;

  const patchMode = (mode: Mode, patch: Partial<ModeState>): void => {
    set((state) => ({ modes: { ...state.modes, [mode]: { ...state.modes[mode], ...patch } } }));
  };

  // 追加一个事件只换掉它所属的那一轮，其余轮次保持原引用：界面按轮次记忆，没变的轮次不会重算。
  const appendEvent = (mode: Mode, event: TaskEvent): void => {
    const entry = { seq: event.seq, kind: event.kind, text: event.payload };
    set((state) => {
      const current = state.modes[mode];
      let changed = false;
      const turns = current.turns.map((turn) => {
        if (turn.task_id !== event.task_id) {
          return turn;
        }
        const events = turn.events ?? [];
        if (events.some((existing) => existing.seq === event.seq)) {
          return turn; // 重复的序号来自重放，丢掉它
        }
        changed = true;
        return { ...turn, events: [...events, entry] };
      });
      if (!changed && !current.turns.some((turn) => turn.task_id === event.task_id)) {
        // 事件到了而这一轮还不在列表里（读取历史恰好失败）：先建一个进行中的占位，历史读通后会被替换。
        turns.push({ task_id: event.task_id, state: "running", events: [entry] });
        changed = true;
      }
      return changed ? { modes: { ...state.modes, [mode]: { ...current, turns } } } : state;
    });
  };

  const loadHistory = async (mode: Mode, resume: boolean): Promise<void> => {
    const sessionID = get().modes[mode].sessionID;
    if (sessionID === null) {
      return;
    }
    try {
      const turns = (await ChatService.ListHistory(sessionID)) ?? [];
      if (get().modes[mode].sessionID !== sessionID) {
        return;
      }
      patchMode(mode, { turns });
      // 刷新或重启后，还有任务在跑就接着上次的序号继续读，不重发任何模型请求。
      if (!resume || streams.has(mode)) {
        return;
      }
      const running = turns.filter((turn) => turn.state === "running").at(-1);
      if (running !== undefined) {
        void follow(mode, running.task_id, maxSeq(running));
      }
    } catch (error) {
      patchMode(mode, { error: "读取对话历史失败：" + describeError(error) });
    }
  };

  // follow 读一个任务的事件流直到任务结束。连接闪断时接着上次的序号续读：事件都已落库，续读不丢也不会重复计费。
  const follow = async (mode: Mode, taskID: string, afterSeq: number): Promise<void> => {
    const sessionID = get().modes[mode].sessionID;
    const controller = new AbortController();
    streams.set(mode, controller);
    patchMode(mode, { activeTaskID: taskID });
    try {
      await followTask(
        afterSeq,
        {
          signal: controller.signal,
          open: (cursor, emit) => streamTaskEvents(get().eventURL, get().token, taskID, cursor, controller.signal, emit),
          isSettled: async () => {
            await loadHistory(mode, false);
            const turn = get().modes[mode].turns.find((item) => item.task_id === taskID);
            return turn !== undefined && turn.state !== "running";
          },
        },
        (event) => appendEvent(mode, event),
        (reconnecting) => {
          if (get().modes[mode].sessionID === sessionID) {
            patchMode(mode, { notice: reconnecting ? { text: "事件流中断，正在重新连接…", action: null } : null });
          }
        },
      );
    } catch (error) {
      if (!controller.signal.aborted) {
        patchMode(mode, { error: "事件流中断，重新连接没有成功：" + describeError(error) });
      }
    } finally {
      if (streams.get(mode) !== controller) {
        return;
      }
      streams.delete(mode);
      // 期间切换过项目就不再去动新会话的状态。
      if (get().modes[mode].sessionID !== sessionID) {
        return;
      }
      await loadHistory(mode, false);
      if (get().modes[mode].sessionID === sessionID) {
        patchMode(mode, { activeTaskID: null });
        await get().refreshUsage().catch((error: unknown) => patchMode(mode, { error: "读取用量失败：" + describeError(error) }));
      }
    }
  };

  const persistDraft = async (mode: Mode, sessionID: string, text: string): Promise<void> => {
    if (savedDrafts.get(mode) === text) {
      return;
    }
    try {
      await ChatService.SaveDraft(sessionID, text);
      savedDrafts.set(mode, text);
    } catch (error) {
      patchMode(mode, { error: "草稿保存失败：" + describeError(error) });
    }
  };

  const clearDraftTimer = (mode: Mode): void => {
    const pending = draftTimers.get(mode);
    if (pending !== undefined) {
      clearTimeout(pending);
      draftTimers.delete(mode);
    }
  };

  const stopMode = (mode: Mode): void => {
    streams.get(mode)?.abort();
    streams.delete(mode);
    clearDraftTimer(mode);
  };

  // flushDraft 立刻把一个模式的草稿写回后端；关窗前等不及防抖定时器时用它。
  const flushDraft = async (mode: Mode): Promise<void> => {
    clearDraftTimer(mode);
    const { sessionID, draft } = get().modes[mode];
    if (sessionID !== null) {
      await persistDraft(mode, sessionID, draft);
    }
  };

  const openMode = async (mode: Mode, projectID: string): Promise<void> => {
    const session = await ChatService.OpenModeSession(projectID, mode);
    if (session === null) {
      throw new Error("后端没有返回会话");
    }
    const previous = get().modes[mode];
    const isNew = previous.sessionID !== session.SessionID;
    patchMode(mode, {
      sessionID: session.SessionID,
      draft: isNew ? session.DraftText : previous.draft,
      turns: isNew ? [] : previous.turns,
      sending: isNew ? false : previous.sending,
      activeTaskID: isNew ? null : previous.activeTaskID,
      notice: null,
      error: null,
    });
    if (isNew) {
      savedDrafts.set(mode, session.DraftText);
    }
    await loadHistory(mode, true);
  };

  const loadRecent = async (): Promise<void> => {
    const recent = toProjects(await ProjectService.ListRecent());
    set((state) => {
      const current = state.project;
      const refreshed = current === null ? null : recent.find((item) => item.ProjectID === current.ProjectID);
      return { recent, project: refreshed ?? current };
    });
  };

  /** enterProject 载入一个已登记的项目：只读最新快照，不重新扫描，也不发任何模型请求。 */
  const enterProject = async (project: Project): Promise<void> => {
    set({ busy: true, error: null });
    try {
      const revision = await ProjectService.CurrentRevision(project.ProjectID);
      const files = (await ProjectService.ListFiles(project.ProjectID)) ?? [];
      for (const mode of allModes) {
        const state = get().modes[mode];
        stopMode(mode);
        if (state.sessionID !== null) {
          await persistDraft(mode, state.sessionID, state.draft);
        }
      }
      set({ project, revision, files });
      for (const mode of allModes) {
        await openMode(mode, project.ProjectID);
      }
    } catch (error) {
      set({ error: "打开项目失败：" + describeError(error) });
    } finally {
      set({ busy: false });
    }
  };

  const boot = async (): Promise<void> => {
    try {
      const [version, eventURL, token, modelConfig, providers, usage, recent] = await Promise.all([
        ShellService.AppVersion(),
        ShellService.EventURL(),
        ShellService.EventToken(),
        SettingsService.LoadModelConfig(),
        SettingsService.ListProviders(),
        SettingsService.GetUsageSummary(),
        ProjectService.ListRecent(),
      ]);
      const projects = toProjects(recent);
      set({ version, eventURL, token, modelConfig, providers: providers ?? [], usage: usage ?? [], recent: projects });
      const first = projects[0];
      if (first) {
        await enterProject(first);
      }
    } catch (error) {
      set({ error: "启动失败：" + describeError(error) });
    } finally {
      set({ ready: true });
    }
  };

  const setDraft = (mode: Mode, text: string): void => {
    const sessionID = get().modes[mode].sessionID;
    patchMode(mode, { draft: text, notice: null });
    if (sessionID === null) {
      return;
    }
    clearDraftTimer(mode);
    draftTimers.set(
      mode,
      setTimeout(() => {
        draftTimers.delete(mode);
        void persistDraft(mode, sessionID, text);
      }, draftSaveDelay),
    );
  };

  return {
    ready: false,
    version: "",
    eventURL: "",
    token: "",
    nav: "projects",
    lastMode: "coding",
    busy: false,
    error: null,
    project: null,
    revision: null,
    files: [],
    recent: [],
    modes: { coding: emptyMode(), audit: emptyMode() },
    modelConfig: emptyModelConfig,
    providers: [],
    usage: [],

    init: () => (booting ??= boot()),

    setNav: (nav) => set(nav === "coding" || nav === "audit" ? { nav, lastMode: nav } : { nav }),

    dismissError: () => set({ error: null }),

    openFolder: async () => {
      if (get().busy) {
        return;
      }
      set({ busy: true, error: null });
      let path = "";
      try {
        path = await ShellService.ChooseFolder();
      } catch (error) {
        set({ error: "选择文件夹失败：" + describeError(error) });
      } finally {
        set({ busy: false });
      }
      if (path !== "") {
        await get().openPath(path);
      }
    },

    // OpenProject 会核对目录、登记项目并扫描出一份新版本；路径失效时它会把原因报回来。
    openPath: async (path) => {
      const target = path.trim();
      if (get().busy || target === "") {
        return;
      }
      set({ busy: true, error: null });
      try {
        const project = await ProjectService.OpenProject(target);
        if (project === null) {
          throw new Error("后端没有返回项目");
        }
        await loadRecent();
        await enterProject(project);
      } catch (error) {
        set({ error: "打开文件夹失败：" + describeError(error) });
      } finally {
        set({ busy: false });
      }
    },

    refreshRevision: async () => {
      const project = get().project;
      if (project === null || get().busy) {
        return;
      }
      set({ busy: true, error: null });
      try {
        const revision = await ProjectService.RefreshRevision(project.ProjectID);
        const files = (await ProjectService.ListFiles(project.ProjectID)) ?? [];
        set({ revision, files });
        // 两个会话都要跟到新版本上；会话与草稿保持不变。
        for (const mode of allModes) {
          await openMode(mode, project.ProjectID);
        }
      } catch (error) {
        set({ error: "重新扫描失败：" + describeError(error) });
      } finally {
        set({ busy: false });
      }
    },

    updateScope: async (allowed, denied) => {
      const project = get().project;
      if (project === null) {
        return;
      }
      set({ error: null });
      try {
        await ProjectService.UpdateScope(project.ProjectID, allowed, denied);
        await loadRecent();
      } catch (error) {
        set({ error: "保存读取范围失败：" + describeError(error) });
        return;
      }
      // 范围变了，文件清单要跟着重新扫描；refreshRevision 自己负责忙碌状态。
      await get().refreshRevision();
    },

    setDraft,

    flushAllDrafts: async () => {
      for (const mode of allModes) {
        await flushDraft(mode);
      }
    },

    insertMention: (mode, start, end, path) => {
      const draft = get().modes[mode].draft;
      setDraft(mode, draft.slice(0, start) + "@" + path + " " + draft.slice(end));
    },

    appendMention: (mode, path) => {
      const draft = get().modes[mode].draft;
      const prefix = draft === "" || draft.endsWith(" ") ? draft : draft + " ";
      setDraft(mode, prefix + "@" + path + " ");
    },

    send: async (mode) => {
      const state = get();
      const current = state.modes[mode];
      const text = current.draft.trim();
      if (state.project === null || current.sessionID === null) {
        patchMode(mode, { notice: { text: "请先在「项目」页打开一个文件夹。", action: "projects" } });
        return;
      }
      if (text === "" || state.busy || current.sending) {
        return;
      }
      if (current.activeTaskID !== null) {
        patchMode(mode, { notice: { text: "这个会话还有进行中的提问，请等它结束或先停止。", action: null } });
        return;
      }
      if (!isModelUsable(state.modelConfig, state.providers)) {
        patchMode(mode, { notice: { text: "还没有可用的模型或密钥，请先到「设置」页配置。", action: "settings" } });
        return;
      }
      patchMode(mode, { notice: null, error: null, sending: true });
      try {
        const taskID = await ChatService.SendPrompt(current.sessionID, text, state.modelConfig);
        if (get().modes[mode].sessionID !== current.sessionID) {
          return;
        }
        if (get().modes[mode].draft === current.draft) {
          clearDraftTimer(mode);
          patchMode(mode, { draft: "" });
          await persistDraft(mode, current.sessionID, "");
        }
        await loadHistory(mode, false);
        if (get().modes[mode].sessionID !== current.sessionID) {
          return;
        }
        const turn = get().modes[mode].turns.find((item) => item.task_id === taskID);
        await follow(mode, taskID, maxSeq(turn));
      } catch (error) {
        if (get().modes[mode].sessionID === current.sessionID) {
          patchMode(mode, { error: sendFailure(error) });
        }
      } finally {
        if (get().modes[mode].sessionID === current.sessionID) {
          patchMode(mode, { sending: false });
        }
      }
    },

    cancel: async (mode) => {
      const sessionID = get().modes[mode].sessionID;
      if (sessionID === null) {
        return;
      }
      try {
        await ChatService.CancelPrompt(sessionID);
      } catch (error) {
        patchMode(mode, { error: "取消失败：" + describeError(error) });
      }
    },

    saveModelConfig: async (config) => {
      await SettingsService.SaveModelConfig(config);
      set({ modelConfig: config });
    },

    saveProviderKey: async (provider, apiKey) => {
      await SettingsService.SaveProviderKey(provider, apiKey);
      set({ providers: (await SettingsService.ListProviders()) ?? [] });
    },

    refreshUsage: async () => {
      set({ usage: (await SettingsService.GetUsageSummary()) ?? [] });
    },
  };
});
