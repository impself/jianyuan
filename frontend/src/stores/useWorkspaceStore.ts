import { create } from "zustand";

import { ShellService } from "../../bindings/yuanjian/cmd/yuanjian";
import { ChatService, ProjectService, SandboxService, SettingsService } from "../../bindings/yuanjian/internal/app";
import type { ChatTurn, ModelConfig, ModelUsage, SessionSummary } from "../../bindings/yuanjian/internal/app";
import type { RuntimeInfo } from "../../bindings/yuanjian/internal/sandbox";
import type { Project, Revision } from "../../bindings/yuanjian/internal/store";
import { draftJournal } from "../lib/draftJournal";
import { describeError, sendFailure } from "../lib/errors";
import { directoryNodes } from "../lib/fileTree";
import type { DirectoryListing } from "../lib/fileTree";
import { streamTaskEvents } from "../lib/events";
import type { TaskEvent } from "../lib/events";
import { followTask } from "../lib/follow";

/** Mode 是两个平等的主视图：编码与审计各自拥有独立的多 Pi 会话集合与草稿。 */
export type Mode = "coding" | "audit";
export type NavKey = "projects" | "coding" | "audit" | "tasks" | "extensions" | "settings";

const allModes: readonly Mode[] = ["coding", "audit"];
const workspaceDraftKey = (projectID: string, mode: Mode): string => projectID + ":" + mode;

/** draftSaveDelay 是输入停止多久后把草稿写回后端；切换视图不会触发写入。 */
const draftSaveDelay = 400;

interface Notice {
  text: string;
  /** 提示里可以一键跳转的页面；没有可跳转动作时为 null。 */
  action: NavKey | null;
}

interface SessionSnapshot {
  draft: string;
  turns: ChatTurn[];
  sending: boolean;
  activeTaskID: string | null;
  notice: Notice | null;
  error: string | null;
}

interface ModeState extends SessionSnapshot {
  sessionID: string | null;
  sessions: SessionSummary[];
}

function emptySnapshot(draft = ""): SessionSnapshot {
  return { draft, turns: [], sending: false, activeTaskID: null, notice: null, error: null };
}

function emptyMode(draft = ""): ModeState {
  return { sessionID: null, sessions: [], ...emptySnapshot(draft) };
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
  browseEpoch: number;
  directories: ReadonlyMap<string, DirectoryListing>;
  files: string[];
  recent: Project[];
  approvalEpoch: number;
  modes: Record<Mode, ModeState>;
  modelConfig: ModelConfig;
  providers: string[];
  usage: ModelUsage[];
  containerRuntime: RuntimeInfo | null;

  init(): Promise<void>;
  setNav(nav: NavKey): void;
  dismissError(): void;
  openFolder(): Promise<void>;
  openPath(path: string): Promise<void>;
  loadDirectory(path: string): Promise<void>;
  refreshRevision(): Promise<void>;
  updateScope(allowed: string[], denied: string[]): Promise<void>;
  newSession(mode: Mode): Promise<void>;
  selectSession(mode: Mode, sessionID: string): Promise<void>;
  renameSession(mode: Mode, sessionID: string, title: string): Promise<void>;
  deleteSession(mode: Mode, sessionID: string): Promise<boolean>;
  setDraft(mode: Mode, text: string): void;
  flushAllDrafts(): Promise<boolean>;
  insertMention(mode: Mode, start: number, end: number, path: string): void;
  appendMention(mode: Mode, path: string): void;
  send(mode: Mode): Promise<void>;
  cancel(mode: Mode): Promise<void>;
  saveModelConfig(config: ModelConfig): Promise<void>;
  saveProviderKey(provider: string, apiKey: string): Promise<void>;
  refreshUsage(): Promise<void>;
  refreshContainerRuntime(): Promise<void>;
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
  // 事件流、草稿防抖定时器与非当前会话快照均按 sessionID 索引：切会话不打断后台回答。
  const streams = new Map<string, AbortController>();
  const draftTimers = new Map<string, ReturnType<typeof setTimeout>>();
  const sessionCache = new Map<string, SessionSnapshot>();
  const savedDrafts = new Map<string, string>();
  const draftWrites = new Map<string, Promise<boolean>>();
  let booting: Promise<void> | null = null;

  const snapshotOf = (sessionID: string): SessionSnapshot => sessionCache.get(sessionID) ?? emptySnapshot();

  const patchMode = (mode: Mode, patch: Partial<ModeState>): void => {
    set((state) => ({ modes: { ...state.modes, [mode]: { ...state.modes[mode], ...patch } } }));
  };

  const patchSession = (mode: Mode, sessionID: string, patch: Partial<SessionSnapshot>): void => {
    const next: SessionSnapshot = { ...snapshotOf(sessionID), ...patch };
    sessionCache.set(sessionID, next);
    set((state) => {
      const current = state.modes[mode];
      const sessions =
        "activeTaskID" in patch
          ? current.sessions.map((item) =>
              item.session_id === sessionID ? { ...item, running: next.activeTaskID !== null } : item,
            )
          : current.sessions;
      if (current.sessionID !== sessionID) {
        return sessions === current.sessions ? state : { modes: { ...state.modes, [mode]: { ...current, sessions } } };
      }
      return {
        modes: {
          ...state.modes,
          [mode]: { ...current, ...patch, sessions },
        },
      };
    });
  };

  const refreshSessions = async (mode: Mode, projectID: string): Promise<SessionSummary[]> => {
    const raw = (await ChatService.ListModeSessions(projectID, mode)) ?? [];
    if (get().project?.ProjectID !== projectID) {
      return raw;
    }
    const enriched = raw.map((item) => ({
      ...item,
      running: item.running || streams.has(item.session_id),
    }));
    patchMode(mode, { sessions: enriched });
    return enriched;
  };

  // 追加一个事件只换掉它所属的那一轮，其余轮次保持原引用：界面按轮次记忆，没变的轮次不会重算。
  const appendEvent = (mode: Mode, sessionID: string, event: TaskEvent): void => {
    const entry = { seq: event.seq, kind: event.kind, text: event.payload };
    const snap = snapshotOf(sessionID);
    let changed = false;
    const turns = snap.turns.map((turn) => {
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
    if (!changed && !snap.turns.some((turn) => turn.task_id === event.task_id)) {
      // 事件到了而这一轮还不在列表里（读取历史恰好失败）：先建一个进行中的占位，历史读通后会被替换。
      turns.push({ task_id: event.task_id, state: "running", events: [entry] });
      changed = true;
    }
    if (!changed) {
      return;
    }
    sessionCache.set(sessionID, { ...snap, turns });
    set((state) => {
      const current = state.modes[mode];
      const nextApproval = event.kind === "approval_needed" ? state.approvalEpoch + 1 : state.approvalEpoch;
      if (current.sessionID !== sessionID) {
        return nextApproval === state.approvalEpoch ? state : { approvalEpoch: nextApproval };
      }
      return {
        modes: { ...state.modes, [mode]: { ...current, turns } },
        approvalEpoch: nextApproval,
      };
    });
  };

  const loadHistory = async (mode: Mode, sessionID: string, resume: boolean): Promise<void> => {
    try {
      const turns = (await ChatService.ListHistory(sessionID)) ?? [];
      patchSession(mode, sessionID, { turns });
      // 刷新或重启后，还有任务在跑就接着上次的序号继续读，不重发任何模型请求。
      if (!resume || streams.has(sessionID)) {
        return;
      }
      const running = turns.filter((turn) => turn.state === "running").at(-1);
      if (running !== undefined) {
        void follow(mode, sessionID, running.task_id, maxSeq(running));
      }
    } catch (error) {
      patchSession(mode, sessionID, { error: "读取对话历史失败：" + describeError(error) });
    }
  };

  // follow 读一个任务的事件流直到任务结束。连接闪断时接着上次的序号续读：事件都已落库，续读不丢也不会重复计费。
  const follow = async (mode: Mode, sessionID: string, taskID: string, afterSeq: number): Promise<void> => {
    const controller = new AbortController();
    streams.set(sessionID, controller);
    patchSession(mode, sessionID, { activeTaskID: taskID });
    const projectID = get().project?.ProjectID ?? null;
    try {
      await followTask(
        afterSeq,
        {
          signal: controller.signal,
          open: (cursor, emit) => streamTaskEvents(get().eventURL, get().token, taskID, cursor, controller.signal, emit),
          isSettled: async () => {
            await loadHistory(mode, sessionID, false);
            const turn = snapshotOf(sessionID).turns.find((item) => item.task_id === taskID);
            return turn !== undefined && turn.state !== "running";
          },
        },
        (event) => appendEvent(mode, sessionID, event),
        (reconnecting) => {
          patchSession(mode, sessionID, { notice: reconnecting ? { text: "事件流中断，正在重新连接…", action: null } : null });
        },
      );
    } catch (error) {
      if (!controller.signal.aborted) {
        patchSession(mode, sessionID, { error: "事件流中断，重新连接没有成功：" + describeError(error) });
      }
    } finally {
      if (streams.get(sessionID) !== controller) {
        return;
      }
      streams.delete(sessionID);
      if (get().project?.ProjectID !== projectID) {
        return;
      }
      await loadHistory(mode, sessionID, false);
      patchSession(mode, sessionID, { activeTaskID: null });
      if (projectID !== null) {
        await refreshSessions(mode, projectID).catch(() => undefined);
      }
      await get().refreshUsage().catch((error: unknown) => patchSession(mode, sessionID, { error: "读取用量失败：" + describeError(error) }));
    }
  };

  const persistDraft = async (mode: Mode, sessionID: string, text: string): Promise<boolean> => {
    const write = (draftWrites.get(sessionID) ?? Promise.resolve()).then(async () => {
      try {
        if (savedDrafts.get(sessionID) !== text) {
          await ChatService.SaveDraft(sessionID, text);
          savedDrafts.set(sessionID, text);
        }
        draftJournal.acknowledge(sessionID, text);
        return true;
      } catch (error) {
        const message = "草稿保存失败：" + describeError(error);
        patchSession(mode, sessionID, { error: message });
        set({ error: message });
        return false;
      }
    });
    draftWrites.set(sessionID, write);
    const saved = await write;
    if (draftWrites.get(sessionID) === write) draftWrites.delete(sessionID);
    return saved;
  };

  const clearDraftTimer = (sessionID: string): void => {
    const pending = draftTimers.get(sessionID);
    if (pending !== undefined) {
      clearTimeout(pending);
      draftTimers.delete(sessionID);
    }
  };

  const stopAllSessions = (): void => {
    for (const controller of streams.values()) {
      controller.abort();
    }
    streams.clear();
    for (const timer of draftTimers.values()) {
      clearTimeout(timer);
    }
    draftTimers.clear();
  };

  const flushSessionDraft = async (mode: Mode, sessionID: string): Promise<boolean> => {
    clearDraftTimer(sessionID);
    return persistDraft(mode, sessionID, snapshotOf(sessionID).draft);
  };

  const activateSession = async (
    mode: Mode,
    projectID: string,
    sessionID: string,
    fallbackDraft: string,
    clearUnlockedDraft: boolean,
  ): Promise<void> => {
    const previousID = get().modes[mode].sessionID;
    if (previousID !== null && previousID !== sessionID && draftTimers.has(previousID)) {
      void flushSessionDraft(mode, previousID);
    }
    const cached = sessionCache.get(sessionID);
    let snap: SessionSnapshot;
    if (cached !== undefined) {
      snap = cached;
    } else {
      const pending = draftJournal.read(sessionID);
      const draftKey = workspaceDraftKey(projectID, mode);
      const unlockedDraft = clearUnlockedDraft ? draftJournal.read(draftKey) : null;
      const draft = pending ?? unlockedDraft ?? fallbackDraft;
      snap = emptySnapshot(draft);
      sessionCache.set(sessionID, snap);
      savedDrafts.set(sessionID, fallbackDraft);
      if ((pending !== null || unlockedDraft !== null) &&
        (await persistDraft(mode, sessionID, draft)) && unlockedDraft !== null) {
        draftJournal.acknowledge(draftKey, unlockedDraft);
      }
    }
    patchMode(mode, { sessionID, ...snap });
    await refreshSessions(mode, projectID);
    if (!streams.has(sessionID)) {
      await loadHistory(mode, sessionID, true);
    }
  };

  const openMode = async (mode: Mode, projectID: string): Promise<void> => {
    const session = await ChatService.OpenModeSession(projectID, mode);
    if (session === null) {
      throw new Error("后端没有返回会话");
    }
    await activateSession(mode, projectID, session.SessionID, session.DraftText, true);
  };

  const loadRecent = async (): Promise<void> => {
    const recent = toProjects(await ProjectService.ListRecent());
    set((state) => {
      const current = state.project;
      const refreshed = current === null ? null : recent.find((item) => item.ProjectID === current.ProjectID);
      return { recent, project: refreshed ?? current };
    });
  };

  const enterProject = async (project: Project): Promise<void> => {
    set({ busy: true, error: null });
    try {
      const revision = await ProjectService.CurrentRevision(project.ProjectID);
      const sameProject = get().project?.ProjectID === project.ProjectID;
      if (!sameProject) {
        const pendingDraftIDs = new Set<string>(draftTimers.keys());
        for (const mode of allModes) {
          const sid = get().modes[mode].sessionID;
          if (sid !== null) pendingDraftIDs.add(sid);
        }
        stopAllSessions();
        for (const sid of pendingDraftIDs) {
          const owner: Mode = get().modes.audit.sessions.some((item) => item.session_id === sid) ? "audit" : "coding";
          await persistDraft(owner, sid, snapshotOf(sid).draft);
        }
        sessionCache.clear();
        savedDrafts.clear();
      }
      set((state) => ({
        project, revision,
        browseEpoch: state.browseEpoch + 1,
        directories: new Map(), files: [],
        modes: sameProject ? state.modes : {
          coding: emptyMode(draftJournal.read(workspaceDraftKey(project.ProjectID, "coding")) ?? ""),
          audit: emptyMode(draftJournal.read(workspaceDraftKey(project.ProjectID, "audit")) ?? ""),
        },
      }));
      if (revision !== null) {
        for (const mode of allModes) {
          await openMode(mode, project.ProjectID);
        }
      }
    } catch (error) {
      set({ error: "打开项目失败：" + describeError(error) });
    } finally {
      set({ busy: false });
    }
  };

  const lockRevision = async (projectID: string): Promise<void> => {
    const revision = await ProjectService.RefreshRevision(projectID);
    if (revision === null) throw new Error("后端没有返回版本");
    set({ revision });
    for (const mode of allModes) {
      // 若当前模式已停在某个会话上，刷新版本不得强行切走用户的浏览位置。
      if (get().modes[mode].sessionID === null) {
        await openMode(mode, projectID);
      }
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
      void get().refreshContainerRuntime();
    }
  };

  const setDraft = (mode: Mode, text: string): void => {
    const { modes, project } = get();
    const sessionID = modes[mode].sessionID;
    if (sessionID !== null) {
      patchSession(mode, sessionID, { draft: text, notice: null });
    } else {
      patchMode(mode, { draft: text, notice: null });
    }
    const key = sessionID ?? (project === null ? null : workspaceDraftKey(project.ProjectID, mode));
    if (key === null) return;
    // 刷新和系统关窗不会等待 Go 调用；SQLite 确认保存前保留当前会话的待写内容。
    try {
      draftJournal.stage(key, text);
    } catch (error) {
      if (sessionID !== null) {
        patchSession(mode, sessionID, { error: "无法暂存草稿：" + describeError(error) });
      } else {
        patchMode(mode, { error: "无法暂存草稿：" + describeError(error) });
      }
    }
    if (sessionID === null) return;
    clearDraftTimer(sessionID);
    draftTimers.set(
      sessionID,
      setTimeout(() => {
        draftTimers.delete(sessionID);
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
    browseEpoch: 0,
    directories: new Map(),
    files: [],
    recent: [],
    approvalEpoch: 0,
    modes: { coding: emptyMode(), audit: emptyMode() },
    modelConfig: emptyModelConfig,
    providers: [],
    usage: [],
    containerRuntime: null,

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

    loadDirectory: async (path) => {
      const { project, browseEpoch, directories } = get();
      if (project === null) return;
      const status = directories.get(path)?.status;
      if (status === "ready" || status === "loading") return;
      set({ directories: new Map(directories).set(path, { status: "loading" }) });
      try {
        const entries = directoryNodes(path, await ProjectService.ListDirectory(project.ProjectID, path));
        set((state) => state.browseEpoch !== browseEpoch ? state : {
          directories: new Map(state.directories).set(path, { status: "ready", entries }),
          files: [...state.files, ...entries.filter((entry) => !entry.isDirectory).map((entry) => entry.path)],
        });
      } catch (error) {
        set((state) => state.browseEpoch !== browseEpoch ? state : {
          directories: new Map(state.directories).set(path, { status: "error", message: describeError(error) }),
        });
      }
    },

    refreshRevision: async () => {
      const project = get().project;
      if (project === null || get().busy) {
        return;
      }
      set({ busy: true, error: null });
      try {
        await lockRevision(project.ProjectID);
        set((state) => ({ browseEpoch: state.browseEpoch + 1, directories: new Map(), files: [] }));
      } catch (error) {
        set({ error: "重新扫描失败：" + describeError(error) });
      } finally {
        set({ busy: false });
      }
    },

    updateScope: async (allowed, denied) => {
      const { project, busy, revision } = get();
      if (project === null || busy) {
        return;
      }
      set({ busy: true, error: null });
      try {
        await ProjectService.UpdateScope(project.ProjectID, allowed, denied);
        set((state) => ({ browseEpoch: state.browseEpoch + 1, directories: new Map(), files: [], revision: null }));
        await loadRecent();
        if (revision !== null) await lockRevision(project.ProjectID);
      } catch (error) {
        set({ error: "保存读取范围失败：" + describeError(error) });
      } finally {
        set({ busy: false });
      }
    },

    newSession: async (mode) => {
      const state = get();
      const project = state.project;
      if (project === null) {
        patchMode(mode, { notice: { text: "请先在「项目」页打开一个文件夹。", action: "projects" } });
        return;
      }
      if (state.busy) return;
      set({ busy: true, error: null, nav: mode, lastMode: mode });
      try {
        if (get().revision === null) {
          await lockRevision(project.ProjectID);
        }
        const session = await ChatService.CreateModeSession(project.ProjectID, mode);
        if (session === null) {
          throw new Error("后端没有返回新会话");
        }
        await activateSession(mode, project.ProjectID, session.SessionID, session.DraftText, false);
      } catch (error) {
        patchMode(mode, { error: "新建会话失败：" + describeError(error) });
      } finally {
        set({ busy: false });
      }
    },

    selectSession: async (mode, sessionID) => {
      const project = get().project;
      if (project === null) return;
      set({ nav: mode, lastMode: mode });
      if (get().modes[mode].sessionID === sessionID) return;
      try {
        const target = get().modes[mode].sessions.find((item) => item.session_id === sessionID);
        await activateSession(mode, project.ProjectID, sessionID, target?.draft_text ?? "", false);
      } catch (error) {
        patchMode(mode, { error: "切换会话失败：" + describeError(error) });
      }
    },

    renameSession: async (mode, sessionID, title) => {
      const project = get().project;
      if (project === null) return;
      try {
        await ChatService.RenameSession(sessionID, title);
        await refreshSessions(mode, project.ProjectID);
      } catch (error) {
        patchMode(mode, { error: "重命名会话失败：" + describeError(error) });
      }
    },

    deleteSession: async (mode, sessionID) => {
      const project = get().project;
      if (project === null) return false;
      clearDraftTimer(sessionID);
      try {
        const archived = await ChatService.DeleteSession(sessionID);
        streams.get(sessionID)?.abort();
        streams.delete(sessionID);
        sessionCache.delete(sessionID);
        savedDrafts.delete(sessionID);
        const remaining = await refreshSessions(mode, project.ProjectID);
        if (get().modes[mode].sessionID === sessionID) {
          const next = remaining[0];
          if (next !== undefined) {
            await activateSession(mode, project.ProjectID, next.session_id, next.draft_text, false);
          } else {
            const created = await ChatService.CreateModeSession(project.ProjectID, mode);
            if (created !== null) {
              await activateSession(mode, project.ProjectID, created.SessionID, created.DraftText, false);
            } else {
              patchMode(mode, emptyMode());
            }
          }
        }
        return archived;
      } catch (error) {
        patchMode(mode, { error: sendFailure(error).replace(/^发送失败：/, "删除会话失败：") });
        throw error;
      }
    },

    setDraft,

    flushAllDrafts: async () => {
      const jobs: Promise<boolean>[] = [];
      for (const mode of allModes) {
        const sid = get().modes[mode].sessionID;
        if (sid !== null) {
          jobs.push(flushSessionDraft(mode, sid));
        }
      }
      for (const sid of [...draftTimers.keys()]) {
        const owner: Mode = get().modes.audit.sessions.some((item) => item.session_id === sid) ? "audit" : "coding";
        jobs.push(flushSessionDraft(owner, sid));
      }
      return (await Promise.all(jobs)).every(Boolean);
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
      const project = state.project;
      const current = state.modes[mode];
      const text = current.draft.trim();
      if (project === null) {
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
      let sessionID = current.sessionID;
      if (sessionID !== null) {
        patchSession(mode, sessionID, { notice: null, error: null, sending: true });
      } else {
        patchMode(mode, { notice: null, error: null, sending: true });
      }
      const isCurrent = (): boolean => get().project?.ProjectID === project.ProjectID;
      try {
        if (state.revision === null || sessionID === null) {
          set({ busy: true });
          try {
            if (state.revision === null) await lockRevision(project.ProjectID);
            else await openMode(mode, project.ProjectID);
            sessionID = get().modes[mode].sessionID;
          } finally {
            set({ busy: false });
          }
        }
        if (sessionID === null) throw new Error("后端没有返回会话");
        patchSession(mode, sessionID, { sending: true, notice: null, error: null });
        const taskID = await ChatService.SendPrompt(sessionID, text, state.modelConfig);
        if (!isCurrent()) {
          return;
        }
        if (snapshotOf(sessionID).draft === current.draft) {
          if (get().modes[mode].sessionID === sessionID) {
            setDraft(mode, "");
          } else {
            patchSession(mode, sessionID, { draft: "" });
            draftJournal.stage(sessionID, "");
          }
          clearDraftTimer(sessionID);
          await persistDraft(mode, sessionID, "");
        }
        await refreshSessions(mode, project.ProjectID);
        await loadHistory(mode, sessionID, false);
        const turn = snapshotOf(sessionID).turns.find((item) => item.task_id === taskID);
        await follow(mode, sessionID, taskID, maxSeq(turn));
      } catch (error) {
        if (sessionID !== null && isCurrent()) {
          patchSession(mode, sessionID, { error: sendFailure(error) });
        } else if (isCurrent()) {
          patchMode(mode, { error: sendFailure(error) });
        }
      } finally {
        if (sessionID !== null && isCurrent()) {
          patchSession(mode, sessionID, { sending: false });
        } else if (isCurrent()) {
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
        patchSession(mode, sessionID, { error: "取消失败：" + describeError(error) });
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

    refreshContainerRuntime: async () => {
      try {
        set({ containerRuntime: await SandboxService.DetectRuntime() });
      } catch (error) {
        set({
          containerRuntime: {
            backend: "none",
            binary: "",
            version: "",
            reason: describeError(error),
          },
        });
      }
    },
  };
});
