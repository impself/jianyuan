import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import type * as Monaco from "monaco-editor";
import {
  Archive,
  Check,
  FileDiff,
  RefreshCw,
  RotateCcw,
  ShieldAlert,
  Sparkles,
  Trash2,
} from "lucide-react";
import { toast } from "sonner";

import { ChatService, EditService, SandboxService } from "../../bindings/yuanjian/internal/app";
import type { DiffFileView, TaskReviewSnapshot, WorktreeDiffView, WorktreeTaskSummary } from "../../bindings/yuanjian/internal/app";
import type { Hunk } from "../../bindings/yuanjian/internal/gitws";
import {
  classifyDiffError,
  collectAllHunkIDs,
  groupHunks,
  monacoLanguage,
  toggleGroupSelection,
  toggleHunkSelection,
} from "../lib/diffSelection";
import type { DiffErrorInfo } from "../lib/diffSelection";
import { describeError } from "../lib/errors";
import { ensureMonacoLocal } from "../lib/monaco";
import { useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Banner, Button, Chip, Spinner, fieldLook, join } from "./ui";

const monaco = ensureMonacoLocal();

const defaultActor = "local-operator";

interface MonacoDiffViewProps {
  original: string;
  modified: string;
  language: string;
  theme: "vs" | "vs-dark";
  sideBySide: boolean;
}

/** MonacoDiffView 直接管理 DiffEditor 与 TextModel 释放顺序（先 reset model 再 dispose），消除卸载异常。 */
function MonacoDiffView({ original, modified, language, theme, sideBySide }: MonacoDiffViewProps) {
  const containerRef = useRef<HTMLDivElement>(null);
  const editorRef = useRef<Monaco.editor.IStandaloneDiffEditor | null>(null);
  const modelsRef = useRef<{ original: Monaco.editor.ITextModel; modified: Monaco.editor.ITextModel } | null>(null);

  useEffect(() => {
    const node = containerRef.current;
    if (node === null) return;
    const editor = monaco.editor.createDiffEditor(node, {
      readOnly: true,
      renderSideBySide: sideBySide,
      minimap: { enabled: false },
      scrollBeyondLastLine: false,
      automaticLayout: true,
      fontSize: 12,
      lineHeight: 20,
      renderOverviewRuler: false,
    });
    editorRef.current = editor;
    return () => {
      editor.setModel(null);
      editor.dispose();
      editorRef.current = null;
      modelsRef.current?.original.dispose();
      modelsRef.current?.modified.dispose();
      modelsRef.current = null;
    };
  }, []);

  useEffect(() => {
    monaco.editor.setTheme(theme);
  }, [theme]);

  useEffect(() => {
    editorRef.current?.updateOptions({ renderSideBySide: sideBySide });
  }, [sideBySide]);

  useEffect(() => {
    const editor = editorRef.current;
    if (editor === null) return;
    const nextOriginal = monaco.editor.createModel(original, language);
    const nextModified = monaco.editor.createModel(modified, language);
    const prev = modelsRef.current;
    modelsRef.current = { original: nextOriginal, modified: nextModified };
    editor.setModel({ original: nextOriginal, modified: nextModified });
    prev?.original.dispose();
    prev?.modified.dispose();
  }, [original, modified, language]);

  return <div ref={containerRef} className="h-full w-full" />;
}

interface HunkGroupListProps {
  title: string;
  emptyText: string;
  icon: typeof Sparkles;
  tone: "accent" | "warn";
  hunks: readonly Hunk[];
  selectedSet: ReadonlySet<string>;
  activePath: string | null;
  onSelectFile: (path: string) => void;
  onToggleHunk: (id: string, checked: boolean) => void;
  onToggleAll: (checked: boolean) => void;
  onMove: (id: string) => void;
  moving: boolean;
}

function HunkGroupList({
  title,
  emptyText,
  icon: Icon,
  tone,
  hunks,
  selectedSet,
  activePath,
  onSelectFile,
  onToggleHunk,
  onToggleAll,
  onMove,
  moving,
}: HunkGroupListProps) {
  const checkedCount = hunks.filter((item) => selectedSet.has(item.id)).length;
  const allChecked = hunks.length > 0 && checkedCount === hunks.length;

  return (
    <section aria-label={title} className="prism-surface flex min-w-0 flex-col rounded-[10px] border border-line">
      <div className="flex items-center justify-between gap-2 border-b border-line px-2.5 py-1.5">
        <div className="flex min-w-0 items-center gap-1.5">
          <Icon className={join("size-3.5 shrink-0", tone === "accent" ? "text-accent" : "text-warn")} aria-hidden="true" />
          <span className="truncate text-[11px] font-medium text-fg">{title}</span>
          <Chip tone={tone === "accent" ? "accent" : "warn"}>
            <span className="num">
              {checkedCount}/{hunks.length}
            </span>
          </Chip>
        </div>
        {hunks.length > 0 && (
          <button
            type="button"
            className="shrink-0 rounded-[5px] px-1.5 py-0.5 text-[11px] text-fg-subtle hover:bg-hover hover:text-fg"
            onClick={() => onToggleAll(!allChecked)}
          >
            {allChecked ? "全不选" : "全选"}
          </button>
        )}
      </div>

      {hunks.length === 0 ? (
        <p className="px-2.5 py-2 text-[11px] text-fg-ghost">{emptyText}</p>
      ) : (
        <ul className="max-h-36 divide-y divide-line overflow-y-auto">
          {hunks.map((hunk) => {
            const checked = selectedSet.has(hunk.id);
            const isActive = activePath === hunk.path;
            return (
              <li
                key={hunk.id}
                className={join(
                  "flex items-center gap-2 px-2.5 py-1.5 text-[11px] transition-colors",
                  isActive ? "bg-accent-soft" : "hover:bg-pill",
                )}
              >
                <input
                  type="checkbox"
                  aria-label={`选择 ${hunk.path} #${hunk.index}`}
                  checked={checked}
                  onChange={(event) => onToggleHunk(hunk.id, event.target.checked)}
                  className="size-3.5 shrink-0 accent-[var(--prism-accent)]"
                />
                <button
                  type="button"
                  onClick={() => onSelectFile(hunk.path)}
                  className="flex min-w-0 flex-1 flex-col text-left"
                  title={`${hunk.path} ${hunk.header}`}
                >
                  <span className="truncate font-mono text-fg">{hunk.path}</span>
                  <span className="flex items-center gap-2 font-mono text-[10px] text-fg-ghost">
                    <span>#{hunk.index}</span>
                    {hunk.new_file && <span className="text-ok">新建</span>}
                    {hunk.deleted && <span className="text-bad">删除</span>}
                    <span className="num text-ok">+{hunk.adds}</span>
                    <span className="num text-bad">-{hunk.deletes}</span>
                  </span>
                </button>
                <button
                  type="button"
                  disabled={moving}
                  className="shrink-0 rounded px-1 text-fg-subtle hover:bg-hover hover:text-fg disabled:opacity-50"
                  onClick={() => onMove(hunk.id)}
                >
                  {tone === "accent" ? "移到清理" : "移到功能"}
                </button>
              </li>
            );
          })}
        </ul>
      )}
    </section>
  );
}

/** DiffApprovalPanel：连接 EditService 的 Monaco 分栏审批面板（功能/清理独立勾选、暂存释放锁、防冲突提示）。 */
export function DiffApprovalPanel() {
  const projectID = useWorkspaceStore((store) => store.project?.ProjectID ?? null);
  const resolvedTheme = useLayoutStore((store) => store.resolvedTheme);
  const diffVersion = useLayoutStore((store) => store.diffVersion);
  const invalidatePreviews = useLayoutStore((store) => store.invalidatePreviews);

  const [tasks, setTasks] = useState<WorktreeTaskSummary[]>([]);
  const [selectedTaskID, setSelectedTaskID] = useState<string | null>(null);
  const [diffView, setDiffView] = useState<WorktreeDiffView | null>(null);
  const [selectedIDs, setSelectedIDs] = useState<string[]>([]);
  const [selectionHash, setSelectionHash] = useState<string>("");
  const [activePath, setActivePath] = useState<string | null>(null);
  const [actor, setActor] = useState<string>(defaultActor);
  const [loading, setLoading] = useState(false);
  const [hashing, setHashing] = useState(false);
  const [busyAction, setBusyAction] = useState<"apply" | "shelve" | "resume" | "group" | "review" | null>(null);
  const [banner, setBanner] = useState<DiffErrorInfo | null>(null);
  const [checkLog, setCheckLog] = useState<string | null>(null);

  const editorWrapRef = useRef<HTMLDivElement>(null);
  const [editorWidth, setEditorWidth] = useState(0);
  const hashRequestSeq = useRef(0);

  useEffect(() => {
    const node = editorWrapRef.current;
    if (node === null || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver((entries) => {
      const width = entries[0]?.contentRect.width ?? 0;
      setEditorWidth(Math.round(width));
    });
    observer.observe(node);
    return () => observer.disconnect();
  }, []);

  const refreshDiff = useCallback(async (pid: string, taskID: string): Promise<void> => {
    hashRequestSeq.current++;
    setHashing(false);
    setSelectionHash("");
    const view = await EditService.GetWorktreeDiff(pid, taskID);
    setDiffView(view);
    const files = view?.files ?? [];
    const nextIDs = view?.all_ids ?? collectAllHunkIDs(files);
    setSelectedIDs(nextIDs);
    setSelectionHash(view?.selection_hash ?? "");
    setActivePath((prev) => {
      if (prev !== null && files.some((item) => item.path === prev)) return prev;
      return files[0]?.path ?? null;
    });
  }, []);

  const refreshTasks = useCallback(
    async (preferTaskID?: string | null): Promise<void> => {
      if (projectID === null) {
        setTasks([]);
        setSelectedTaskID(null);
        setDiffView(null);
        setSelectedIDs([]);
        setSelectionHash("");
        setActivePath(null);
        setBanner(null);
        return;
      }
      setLoading(true);
      try {
        const list = (await EditService.ListWorktreeTasks(projectID)) ?? [];
        setTasks(list);
        const target =
          (preferTaskID ? list.find((item) => item.task_id === preferTaskID) : undefined) ??
          (selectedTaskID ? list.find((item) => item.task_id === selectedTaskID) : undefined) ??
          list.find((item) => item.has_worktree) ??
          list[0] ??
          null;
        setSelectedTaskID(target?.task_id ?? null);
        if (target !== null && target.has_worktree) {
          await refreshDiff(projectID, target.task_id);
        } else {
          setDiffView(null);
          setSelectedIDs([]);
          setSelectionHash("");
          setActivePath(null);
        }
      } catch (error) {
        setBanner(classifyDiffError(describeError(error)));
      } finally {
        setLoading(false);
      }
    },
    [projectID, refreshDiff, selectedTaskID],
  );

  useEffect(() => {
    setBanner(null);
    void refreshTasks();
  }, [projectID, diffVersion]);

  const handleSelectTask = async (task: WorktreeTaskSummary): Promise<void> => {
    if (projectID === null) return;
    setBanner(null);
    setSelectedTaskID(task.task_id);
    if (!task.has_worktree) {
      setDiffView(null);
      setSelectedIDs([]);
      setSelectionHash("");
      setActivePath(null);
      return;
    }
    setLoading(true);
    try {
      await refreshDiff(projectID, task.task_id);
    } catch (error) {
      setBanner(classifyDiffError(describeError(error)));
    } finally {
      setLoading(false);
    }
  };

  const preview = diffView !== null && diffView.task_id === selectedTaskID && diffView.project_id === projectID ? diffView : null;

  const moveHunk = async (id: string, group: "feature" | "cleanup"): Promise<void> => {
    if (preview === null || busyAction !== null) return;
    setBusyAction("group");
    setBanner(null);
    try {
      await EditService.SetHunkGroup(preview.project_id, preview.task_id, preview.preview_hash, id, group);
      await refreshDiff(preview.project_id, preview.task_id);
    } catch (error) {
      setBanner(classifyDiffError(describeError(error)));
    } finally {
      setBusyAction(null);
    }
  };

  const updateSelection = async (nextIDs: string[]): Promise<void> => {
    setSelectedIDs(nextIDs);
    setSelectionHash("");
    if (preview === null) return;
    const seq = ++hashRequestSeq.current;
    if (nextIDs.length === 0) {
      setHashing(false);
      return;
    }
    setHashing(true);
    try {
      const nextHash = await EditService.ComputeSelectionHash(preview.project_id, preview.task_id, preview.preview_hash, nextIDs);
      if (hashRequestSeq.current === seq) {
        setSelectionHash(nextHash);
        setBanner((prev) => (prev?.kind === "hash" ? null : prev));
      }
    } catch (error) {
      if (hashRequestSeq.current === seq) {
        setBanner(classifyDiffError(describeError(error)));
      }
    } finally {
      if (hashRequestSeq.current === seq) {
        setHashing(false);
      }
    }
  };

  const handleApply = async (): Promise<void> => {
    if (preview === null || selectedIDs.length === 0 || selectionHash === "") return;
    const signer = actor.trim();
    if (signer === "") {
      setBanner({ kind: "generic", message: "请填写本地操作者署名后再应用修改。" });
      return;
    }
    setBusyAction("apply");
    setBanner(null);
    try {
      const result = await EditService.ApplySelectedHunks({
        project_id: preview.project_id,
        task_id: preview.task_id,
        actor: signer,
        selected_ids: selectedIDs,
        expected_preview_hash: preview.preview_hash,
        expected_selection_hash: selectionHash,
      });
      if (result?.revision && useWorkspaceStore.getState().project?.ProjectID === preview.project_id) {
        useWorkspaceStore.setState({ revision: result.revision });
      }
      const touched = [...(result?.applied_files ?? []), ...(result?.deleted_files ?? [])];
      if (touched.length > 0) invalidatePreviews(touched);
      toast.success(`已应用 ${touched.length} 个文件并释放写锁`);
      if (result?.cleanup_pending) toast.warning("修改已应用，但工作副本清理未完成。原因已记录到本地日志。");
      await refreshTasks(null);
    } catch (error) {
      const info = classifyDiffError(describeError(error));
      if (info.kind === "hash") setSelectionHash("");
      setBanner(info);
    } finally {
      setBusyAction(null);
    }
  };

  const handleShelve = async (): Promise<void> => {
    if (projectID === null || selectedTaskID === null) return;
    setBusyAction("shelve");
    setBanner(null);
    try {
      await EditService.ShelveDraft(projectID, selectedTaskID);
      toast.success("已暂存草案并释放写锁，可立即发起其他修改");
      await refreshTasks(selectedTaskID);
    } catch (error) {
      setBanner(classifyDiffError(describeError(error)));
    } finally {
      setBusyAction(null);
    }
  };

  const handleResume = async (): Promise<void> => {
    if (projectID === null || selectedTaskID === null) return;
    setBusyAction("resume");
    setBanner(null);
    try {
      const resumed = await EditService.ResumeDraft(projectID, selectedTaskID);
      if (resumed?.diff) {
        toast.success("已恢复草案并重核基线");
      }
      await refreshTasks(selectedTaskID);
    } catch (error) {
      setBanner(classifyDiffError(describeError(error)));
    } finally {
      setBusyAction(null);
    }
  };

  const handleManualReview = async (): Promise<void> => {
    if (preview === null) return;
    const model = useWorkspaceStore.getState().modelConfig;
    setBusyAction("review");
    setBanner(null);
    try {
      await ChatService.RunManualReview(preview.project_id, preview.task_id, model);
      toast.success("已完成独立只读评审");
      await refreshDiff(preview.project_id, preview.task_id);
    } catch (error) {
      setBanner(classifyDiffError(describeError(error)));
    } finally {
      setBusyAction(null);
    }
  };

  const handleLoadCheckLog = async (executionID: string): Promise<void> => {
    try {
      const content = await SandboxService.ReadExecutionLog(executionID);
      setCheckLog(content || "（无日志输出）");
    } catch (error) {
      setBanner(classifyDiffError(describeError(error)));
    }
  };

  const handleRouteToAudit = (review: TaskReviewSnapshot): void => {
    const triggers = review.report?.security_risk_triggers ?? [];
    const summary = triggers.map((t) => `- [${t.category}] ${t.path}:${t.line} ${t.reason}`).join("\n");
    const ws = useWorkspaceStore.getState();
    ws.setDraft("audit", `请对以下编码改动命中的高风险触发器执行安全审计：\n${summary}`);
    ws.setNav("audit");
  };

  const files: readonly DiffFileView[] = diffView?.files ?? [];
  const grouped = useMemo(() => groupHunks(files), [files]);
  const selectedSet = useMemo(() => new Set(selectedIDs), [selectedIDs]);
  const activeFile = files.find((item) => item.path === activePath) ?? files[0] ?? null;
  const activeTask = tasks.find((item) => item.task_id === selectedTaskID) ?? null;

  if (projectID === null) {
    return (
      <div className="flex flex-1 flex-col items-center justify-center gap-2 p-6 text-center text-xs text-fg-ghost">
        <FileDiff className="size-5 text-fg-ghost" aria-hidden="true" />
        <p>打开项目后，编码模式发起的 Worktree 修改会在此展示供逐 Hunk 审批。</p>
      </div>
    );
  }

  return (
    <div className="flex min-h-0 flex-1 flex-col gap-2.5 p-2.5 text-xs">
      <div className="flex shrink-0 items-center justify-between gap-2">
        <div className="flex min-w-0 items-center gap-1.5 overflow-x-auto">
          {tasks.map((task) => {
            const isSelected = task.task_id === selectedTaskID;
            return (
              <button
                key={task.task_id}
                type="button"
                onClick={() => void handleSelectTask(task)}
                className={join(
                  "flex h-6 shrink-0 items-center gap-1.5 rounded-full border px-2.5 text-[11px] transition-colors",
                  isSelected
                    ? "border-accent-border bg-accent-soft font-medium text-accent"
                    : "border-line bg-pill text-fg-subtle hover:bg-hover hover:text-fg",
                )}
              >
                <span className="font-mono">{task.task_id.slice(-6)}</span>
                <span className="text-[10px] text-fg-faint">
                  {task.state === "shelved" ? "已暂存" : task.has_worktree ? "待审批" : task.state}
                </span>
              </button>
            );
          })}
          {tasks.length === 0 && !loading && <span className="text-[11px] text-fg-ghost">当前无待审批或暂存草案</span>}
        </div>
        <Button
          variant="ghost"
          size="icon"
          className="size-6 shrink-0 rounded-[6px]"
          aria-label="刷新 Diff 列表"
          title="刷新待审批修改"
          disabled={loading || busyAction !== null}
          onClick={() => void refreshTasks(selectedTaskID)}
        >
          <RefreshCw className={join("size-3", loading && "animate-spin")} aria-hidden="true" />
        </Button>
      </div>

      {banner !== null && (
        <Banner tone={banner.kind === "conflict" ? "bad" : "warn"}>
          <div className="flex items-start gap-2">
            <ShieldAlert className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
            <span className="min-w-0 flex-1">{banner.message}</span>
          </div>
        </Banner>
      )}

      {loading && activeTask === null ? (
        <div className="flex flex-1 items-center justify-center gap-2 text-fg-ghost">
          <Spinner className="size-3.5" />
          <span>读取修改草案…</span>
        </div>
      ) : activeTask === null ? (
        <div className="flex flex-1 flex-col items-center justify-center gap-2 p-6 text-center text-fg-ghost">
          <FileDiff className="size-5 text-fg-ghost" aria-hidden="true" />
          <p>编码模式修改文件时会自动创建隔离 Worktree，在审批前绝不会修改你的原目录。</p>
        </div>
      ) : activeTask.state === "shelved" && !activeTask.has_worktree ? (
        <div className="prism-surface flex flex-1 flex-col items-center justify-center gap-3 rounded-[12px] border border-line p-6 text-center">
          <Archive className="size-6 text-warn" aria-hidden="true" />
          <div className="space-y-1">
            <h3 className="text-[13px] font-medium text-fg">草案已暂存（写锁已释放）</h3>
            <p className="max-w-xs text-[11px] text-fg-subtle">
              恢复时将重新抢占写锁、重核最新基线摘要，并在隔离 Worktree 内重放 Patch，不会改动原目录。
            </p>
          </div>
          <Button size="small" disabled={busyAction !== null} onClick={() => void handleResume()}>
            {busyAction === "resume" ? <Spinner className="size-3" /> : <RotateCcw className="size-3.5" aria-hidden="true" />}
            恢复草案并重核基线
          </Button>
        </div>
      ) : (
        <>
          {preview !== null && (preview.review || (preview.companion_candidates?.length ?? 0) > 0) && (() => {
            const rv = preview.review;
            const rep = rv?.report;
            const riskCount = rep?.security_risk_triggers?.length ?? 0;
            const dupCount = rep?.duplication_findings?.length ?? 0;
            const archCount = rep?.architecture_violations?.length ?? 0;
            const deadCount = rep?.leftover_dead_code?.length ?? 0;
            const companions = preview.companion_candidates ?? [];
            return (
              <div className="shrink-0 space-y-1.5 rounded-[10px] border border-line bg-pill/45 p-2.5 text-[11px]">
                <div className="flex flex-wrap items-center gap-1.5">
                  {rep && (
                    <Chip tone={rep.classified_tier === "tier3" ? "bad" : rep.classified_tier === "tier2" ? "warn" : "ok"}>
                      {rep.classified_tier.toUpperCase()} · {rep.tier === "none" ? "跳过 AI 评审" : rep.tier}
                    </Chip>
                  )}
                  {rep && (
                    <Chip tone={rep.verdict === "approve" ? "ok" : rep.verdict === "request_changes" ? "bad" : "warn"}>
                      {rep.verdict}
                    </Chip>
                  )}
                  {rv && (
                    <Chip tone={rv.checks.no_container ? "warn" : rv.checks.passed ? "ok" : "bad"}>
                      检查：{rv.checks.no_container ? "未执行(无容器)" : rv.checks.passed ? "通过" : "失败"}
                    </Chip>
                  )}
                  {rv && rv.rework_count > 0 && (
                    <Chip tone={rv.rework_stopped ? "bad" : "accent"}>
                      返工 {rv.rework_count}/2{rv.rework_stopped ? "（已达上限交人工）" : ""}
                    </Chip>
                  )}
                  {rep?.heterogeneous && <Chip tone="accent">异构模型</Chip>}
                  <span className="flex-1" />
                  {rv?.check_execution_id && (
                    <Button variant="ghost" size="small" onClick={() => void handleLoadCheckLog(rv.check_execution_id ?? "")}>
                      查看日志
                    </Button>
                  )}
                  {rv && (rep?.tier === "none" || Boolean(rv.review_error)) && (
                    <Button variant="secondary" size="small" disabled={busyAction !== null} onClick={() => void handleManualReview()}>
                      {busyAction === "review" ? "评审中…" : "手动触发评审"}
                    </Button>
                  )}
                  {rv && riskCount > 0 && (
                    <Button variant="warn" size="small" onClick={() => handleRouteToAudit(rv)}>
                      转安全审计 ({riskCount})
                    </Button>
                  )}
                </div>
                {rv?.review_error && <p className="text-bad">评审失败：{rv.review_error}</p>}
                {(dupCount > 0 || archCount > 0 || deadCount > 0) && (
                  <p className="text-fg-subtle">
                    评审发现：重复 {dupCount} · 分层越界 {archCount} · 遗留死代码 {deadCount}
                  </p>
                )}
                {companions.length > 0 && (
                  <p className="text-warn">
                    伴随清理线索（{companions.length}）：{companions.slice(0, 4).map((c) => c.symbol_ref).join("、")}
                    {companions.length > 4 ? " 等" : ""}
                  </p>
                )}
                {checkLog !== null && (
                  <pre className="max-h-28 overflow-auto rounded border border-line bg-side p-2 font-mono text-[10px] text-fg-subtle">
                    {checkLog}
                  </pre>
                )}
              </div>
            );
          })()}

          <div className="grid shrink-0 grid-cols-1 gap-2 xl:grid-cols-2">
            <HunkGroupList
              title="功能修改"
              emptyText="无功能修改 Hunk"
              icon={Sparkles}
              tone="accent"
              hunks={grouped.feature}
              selectedSet={selectedSet}
              activePath={activeFile?.path ?? null}
              onSelectFile={setActivePath}
              onToggleHunk={(id, checked) => void updateSelection(toggleHunkSelection(selectedIDs, id, checked))}
              onToggleAll={(checked) => void updateSelection(toggleGroupSelection(selectedIDs, grouped.feature, checked))}
              onMove={(id) => void moveHunk(id, "cleanup")}
              moving={busyAction !== null || hashing}
            />
            <HunkGroupList
              title="伴随清理"
              emptyText="无伴随清理 Hunk"
              icon={Trash2}
              tone="warn"
              hunks={grouped.cleanup}
              selectedSet={selectedSet}
              activePath={activeFile?.path ?? null}
              onSelectFile={setActivePath}
              onToggleHunk={(id, checked) => void updateSelection(toggleHunkSelection(selectedIDs, id, checked))}
              onToggleAll={(checked) => void updateSelection(toggleGroupSelection(selectedIDs, grouped.cleanup, checked))}
              onMove={(id) => void moveHunk(id, "feature")}
              moving={busyAction !== null || hashing}
            />
          </div>

          <div
            ref={editorWrapRef}
            className="prism-surface flex min-h-[220px] min-w-0 flex-1 flex-col overflow-hidden rounded-[10px] border border-line"
          >
            {activeFile === null ? (
              <div className="flex flex-1 items-center justify-center text-fg-ghost">当前 Worktree 暂无文件差异</div>
            ) : activeFile.binary ? (
              <div className="flex flex-1 items-center justify-center p-4 text-fg-subtle">
                二进制文件暂不支持逐 Hunk 文本预览与落盘。
              </div>
            ) : (
              <>
                <div className="flex h-7 shrink-0 items-center justify-between gap-2 border-b border-line bg-pill/40 px-2.5 text-[11px] text-fg-subtle">
                  <span className="truncate font-mono text-fg">{activeFile.path}</span>
                  <div className="flex shrink-0 items-center gap-2">
                    {activeFile.truncated && <span className="text-warn">预览已截断</span>}
                    <span className="font-mono text-[10px] text-fg-ghost">
                      {editorWidth >= 540 ? "并排" : "内联"}
                    </span>
                  </div>
                </div>
                <div className="min-h-0 flex-1">
                  <MonacoDiffView
                    original={activeFile.original_content}
                    modified={activeFile.modified_content}
                    language={monacoLanguage(activeFile.path)}
                    theme={resolvedTheme === "dark" ? "vs-dark" : "vs"}
                    sideBySide={editorWidth >= 540}
                  />
                </div>
              </>
            )}
          </div>

          <div className="flex shrink-0 flex-wrap items-center gap-2 border-t border-line pt-2">
            <input
              type="text"
              aria-label="操作者署名"
              value={actor}
              onChange={(event) => setActor(event.target.value)}
              placeholder="署名"
              className={join(fieldLook, "h-7 w-28 px-2 text-[11px]")}
            />
            <span className="num min-w-0 flex-1 truncate font-mono text-[10px] text-fg-ghost" title={selectionHash}>
              {hashing ? "计算摘要…" : selectionHash === "" ? "未选中 Hunk" : `选区 ${selectionHash.slice(7, 19)}`}
            </span>
            <Button
              variant="secondary"
              size="small"
              disabled={busyAction !== null}
              onClick={() => void handleShelve()}
            >
              {busyAction === "shelve" ? <Spinner className="size-3" /> : <Archive className="size-3.5" aria-hidden="true" />}
              保存草案并释放写锁
            </Button>
            <Button
              variant="primary"
              size="small"
              disabled={preview === null || busyAction !== null || hashing || selectedIDs.length === 0 || selectionHash === ""}
              onClick={() => void handleApply()}
            >
              {busyAction === "apply" ? <Spinner className="size-3" /> : <Check className="size-3.5" aria-hidden="true" />}
              应用所选修改
            </Button>
          </div>
        </>
      )}
    </div>
  );
}
