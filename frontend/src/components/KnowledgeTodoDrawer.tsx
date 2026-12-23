import { useCallback, useEffect, useState } from "react";
import { Archive, BookOpenCheck, CheckCheck, FileEdit, FolderSearch, Globe, Plus, RefreshCw, Search, X } from "lucide-react";
import { toast } from "sonner";

import { KnowledgeService } from "../../bindings/yuanjian/internal/app";
import type { Entry, EntryDetail, PromotionPreview, Snippet } from "../../bindings/yuanjian/internal/knowledge";
import { describeError } from "../lib/errors";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Button, Chip, fieldClass } from "./ui";

/** KnowledgeTodoDrawer：发现/创建/编辑核对项目知识、批量待办审批、离线重建与脱敏全局提升。 */
export function KnowledgeTodoDrawer() {
  const project = useWorkspaceStore((store) => store.project);
  const revision = useWorkspaceStore((store) => store.revision);
  const projectID = project?.ProjectID ?? null;
  const revisionID = revision?.RevisionID ?? null;

  const [open, setOpen] = useState(false);
  const [drawerTab, setDrawerTab] = useState<"pending" | "active">("pending");
  const [entries, setEntries] = useState<Entry[]>([]);
  const [activeEntries, setActiveEntries] = useState<Entry[]>([]);
  const [searchQuery, setSearchQuery] = useState("");
  const [searchHits, setSearchHits] = useState<Snippet[] | null>(null);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [preview, setPreview] = useState<PromotionPreview | null>(null);
  const [editing, setEditing] = useState<EntryDetail | null>(null);
  const [editorText, setEditorText] = useState("");
  const [createOpen, setCreateOpen] = useState(false);
  const [newLayer, setNewLayer] = useState<"L2" | "L3" | "L4">("L2");
  const [newTitle, setNewTitle] = useState("");
  const [newBody, setNewBody] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const candidates = entries.filter((e) => e.project_id === projectID && e.status === "candidate");

  const loadPending = useCallback(async () => {
    if (projectID === null) {
      setEntries([]);
      setActiveEntries([]);
      setSelected(new Set());
      return;
    }
    try {
      const [rows, actives] = await Promise.all([
        KnowledgeService.ListPendingKnowledge(projectID),
        KnowledgeService.ListActiveKnowledge(projectID),
      ]);
      const pending = rows ?? [];
      setEntries(pending);
      setActiveEntries(actives ?? []);
      setSelected((prev) => new Set([...prev].filter((id) => pending.some((row) => row.entry_id === id))));
      setError(null);
    } catch (err) {
      setError(describeError(err));
    }
  }, [projectID]);

  const runSearch = async (): Promise<void> => {
    if (projectID === null) return;
    if (searchQuery.trim() === "") {
      setSearchHits(null);
      return;
    }
    setBusy(true);
    try {
      const hits = (await KnowledgeService.SearchKnowledge(projectID, ["L2", "L3", "L4"], searchQuery.trim(), 12)) ?? [];
      setSearchHits(hits);
      setError(null);
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  useEffect(() => {
    void loadPending();
  }, [loadPending, revisionID]);

  if (projectID === null) {
    return null;
  }

  const toggle = (id: string): void => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(id)) next.delete(id);
      else next.add(id);
      return next;
    });
  };

  const discover = async (): Promise<void> => {
    setBusy(true);
    try {
      const found = (await KnowledgeService.DiscoverProjectKnowledge(projectID)) ?? [];
      toast.success(found.length > 0 ? `已发现并登记 ${found.length} 条候选知识` : "未发现新的合法 Frontmatter 知识文件");
      await loadPending();
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const createDraft = async (): Promise<void> => {
    if (newTitle.trim() === "") return;
    setBusy(true);
    try {
      await KnowledgeService.CreateProjectKnowledge({
        project_id: projectID,
        layer: newLayer,
        title: newTitle.trim(),
        body: newBody.trim(),
        bindings: [],
      });
      setNewTitle("");
      setNewBody("");
      setCreateOpen(false);
      toast.success("已创建项目知识候选（核对接受后进入检索）");
      await loadPending();
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const openEditor = async (entryID: string): Promise<void> => {
    setBusy(true);
    try {
      const detail = await KnowledgeService.GetKnowledgeDetail(projectID, entryID);
      setEditing(detail);
      setEditorText(detail?.markdown ?? "");
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const saveEditor = async (): Promise<void> => {
    if (editing === null) return;
    setBusy(true);
    try {
      await KnowledgeService.UpdateKnowledgeMarkdown(projectID, editing.entry_id, editorText);
      toast.success("已更新 Markdown 原件并退回候选待核对");
      setEditing(null);
      await loadPending();
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const decideBatch = async (ids: string[], action: "accept" | "archive"): Promise<void> => {
    if (ids.length === 0) return;
    setBusy(true);
    try {
      await KnowledgeService.BatchDecideKnowledge(projectID, ids.map((entry_id) => ({ entry_id, action })));
      toast.success(action === "accept" ? `已接受 ${ids.length} 条知识` : `已忽略 ${ids.length} 条知识`);
      await loadPending();
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const rebuild = async (): Promise<void> => {
    setBusy(true);
    try {
      await KnowledgeService.RebuildKnowledgeIndex(projectID);
      toast.success("已发现新增原件并离线重建 FTS5 索引");
      await loadPending();
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const openPromotionPreview = async (entryID: string): Promise<void> => {
    setBusy(true);
    try {
      const next = await KnowledgeService.PreviewGlobalPromotion(projectID, entryID);
      setPreview(next);
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const confirmPromote = async (): Promise<void> => {
    if (preview === null) return;
    setBusy(true);
    try {
      await KnowledgeService.PromoteKnowledgeToGlobal(projectID, preview.entry_id);
      setPreview(null);
      toast.success("已脱敏提升至全局知识库");
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="space-y-2">
      <div className="flex items-center gap-1.5">
        <Button variant="ghost" size="small" onClick={() => setOpen((v) => !v)}>
          <BookOpenCheck className="size-3.5" aria-hidden="true" />
          知识待办
          {entries.length > 0 && <Chip tone="warn" className="h-4 text-[10px]">{entries.length}</Chip>}
        </Button>
        <Button variant="ghost" size="icon" title="离线重建知识索引（含扫描新文件）" aria-label="离线重建知识索引" disabled={busy} onClick={() => void rebuild()}>
          <RefreshCw className="size-3.5" aria-hidden="true" />
        </Button>
      </div>

      {open && (
        <div role="region" aria-label="知识库批量待办" className="space-y-2 rounded-[10px] border border-line bg-card/85 p-3 text-xs">
          {error !== null && <p role="alert" className="text-bad">{error}</p>}

          <div className="flex flex-wrap items-center gap-1.5 border-b border-line pb-2">
            <Button
              variant={drawerTab === "pending" ? "secondary" : "ghost"}
              size="small"
              onClick={() => setDrawerTab("pending")}
            >
              待办审批（{entries.length}）
            </Button>
            <Button
              variant={drawerTab === "active" ? "secondary" : "ghost"}
              size="small"
              onClick={() => setDrawerTab("active")}
            >
              已生效与搜索（{activeEntries.length}）
            </Button>
            <span className="flex-1" />
            <Button variant="secondary" size="small" disabled={busy} onClick={() => setCreateOpen((v) => !v)}>
              <Plus className="size-3.5" aria-hidden="true" />
              新建知识
            </Button>
            <Button variant="ghost" size="small" disabled={busy} onClick={() => void discover()}>
              <FolderSearch className="size-3.5" aria-hidden="true" />
              扫描原件
            </Button>
          </div>

          {drawerTab === "pending" && entries.length > 0 && (
            <div className="flex flex-wrap items-center gap-1.5">
              <Button variant="secondary" size="small" disabled={busy || candidates.length === 0} onClick={() => void decideBatch(candidates.map((e) => e.entry_id), "accept")}>
                <CheckCheck className="size-3.5" aria-hidden="true" />
                接受全部候选（{candidates.length}）
              </Button>
              <Button variant="ghost" size="small" disabled={busy || selected.size === 0} onClick={() => void decideBatch([...selected], "archive")}>
                <Archive className="size-3.5" aria-hidden="true" />
                批量忽略 ({selected.size})
              </Button>
            </div>
          )}

          {drawerTab === "active" && (
            <div className="space-y-2">
              <div className="flex items-center gap-1.5">
                <input
                  className={fieldClass}
                  value={searchQuery}
                  onChange={(e) => setSearchQuery(e.target.value)}
                  onKeyDown={(e) => {
                    if (e.key === "Enter") void runSearch();
                  }}
                  placeholder="FTS5 离线全文检索（支持中英文）…"
                  aria-label="知识库全文检索"
                />
                <Button variant="secondary" size="small" disabled={busy} onClick={() => void runSearch()}>
                  <Search className="size-3" aria-hidden="true" />
                  检索
                </Button>
              </div>
              {searchHits !== null ? (
                searchHits.length === 0 ? (
                  <p className="text-[11px] text-fg-ghost">未命中匹配的已生效知识。</p>
                ) : (
                  <ul className="max-h-48 space-y-1.5 overflow-y-auto">
                    {searchHits.map((hit) => (
                      <li key={hit.entry_id} className="space-y-0.5 rounded-[8px] border border-accent-border bg-accent-soft/25 p-2">
                        <div className="flex items-center gap-1.5">
                          <Chip tone="accent" className="h-4 text-[10px]">{hit.layer}</Chip>
                          <span className="font-medium text-fg">{hit.title}</span>
                        </div>
                        <p className="line-clamp-2 text-[11px] text-fg-subtle">{hit.body}</p>
                      </li>
                    ))}
                  </ul>
                )
              ) : activeEntries.length === 0 ? (
                <p className="text-[11px] text-fg-ghost">暂无已生效的 L2–L4 知识。</p>
              ) : (
                <ul className="max-h-48 space-y-1.5 overflow-y-auto">
                  {activeEntries.map((entry) => (
                    <li key={entry.entry_id} className="flex items-center gap-2 rounded-[8px] border border-line bg-pill/50 px-2.5 py-1.5">
                      <Chip tone="ok" className="h-4 text-[10px]">{entry.layer} · 生效</Chip>
                      <span className="min-w-0 flex-1 truncate text-fg" title={entry.title}>{entry.title}</span>
                      {entry.project_id === projectID && (
                        <>
                          <Button variant="ghost" size="small" disabled={busy} onClick={() => void openEditor(entry.entry_id)}>
                            <FileEdit className="size-3" aria-hidden="true" />
                            查看
                          </Button>
                          <Button variant="ghost" size="small" disabled={busy} onClick={() => void openPromotionPreview(entry.entry_id)}>
                            <Globe className="size-3" aria-hidden="true" />
                            提升
                          </Button>
                        </>
                      )}
                    </li>
                  ))}
                </ul>
              )}
            </div>
          )}

          {createOpen && (
            <div className="space-y-1.5 rounded-[8px] border border-line bg-base p-2.5">
              <div className="flex items-center gap-1.5">
                <select
                  aria-label="知识层级"
                  value={newLayer}
                  onChange={(e) => {
                    const val = e.target.value;
                    if (val === "L2" || val === "L3" || val === "L4") setNewLayer(val);
                  }}
                  className="h-7 rounded border border-line bg-side px-2 text-[11px] text-fg"
                >
                  <option value="L2">L2 规范</option>
                  <option value="L3">L3 决策</option>
                  <option value="L4">L4 教训</option>
                </select>
                <input
                  className={fieldClass}
                  value={newTitle}
                  onChange={(e) => setNewTitle(e.target.value)}
                  placeholder="知识标题"
                  aria-label="知识标题"
                />
              </div>
              <textarea
                rows={3}
                value={newBody}
                onChange={(e) => setNewBody(e.target.value)}
                placeholder="填写 Markdown 正文内容…"
                aria-label="知识正文"
                className="w-full rounded border border-line bg-side p-2 text-[11px] text-fg"
              />
              <div className="flex justify-end gap-1.5">
                <Button variant="ghost" size="small" onClick={() => setCreateOpen(false)}>取消</Button>
                <Button variant="primary" size="small" disabled={busy || newTitle.trim() === ""} onClick={() => void createDraft()}>
                  保存候选
                </Button>
              </div>
            </div>
          )}

          {drawerTab === "pending" && (entries.length === 0 ? (
            <p className="text-[11px] text-fg-ghost">暂无待确认或已过期的知识条目。</p>
          ) : (
            <ul className="max-h-48 space-y-1.5 overflow-y-auto">
              {entries.map((entry) => {
                const owned = entry.project_id === projectID;
                return (
                  <li key={entry.entry_id} className="flex items-center gap-2 rounded-[8px] border border-line bg-pill/50 px-2.5 py-1.5">
                    <input
                      type="checkbox"
                      disabled={!owned}
                      aria-label={`选择 ${entry.title}`}
                      checked={selected.has(entry.entry_id)}
                      onChange={() => toggle(entry.entry_id)}
                    />
                    <Chip tone={entry.status === "stale" ? "warn" : "accent"} className="h-4 text-[10px]">
                      {entry.layer} · {entry.status === "stale" ? "过期" : "候选"}
                    </Chip>
                    <span className="min-w-0 flex-1 truncate text-fg" title={entry.title}>{entry.title}</span>
                    {owned && (
                      <>
                        <Button variant="ghost" size="small" disabled={busy} onClick={() => void openEditor(entry.entry_id)}>
                          <FileEdit className="size-3" aria-hidden="true" />
                          核对
                        </Button>
                        <Button variant="ghost" size="small" disabled={busy} onClick={() => void openPromotionPreview(entry.entry_id)}>
                          <Globe className="size-3" aria-hidden="true" />
                          提升
                        </Button>
                      </>
                    )}
                  </li>
                );
              })}
            </ul>
          ))}

          {editing !== null && (
            <div role="dialog" aria-label="核对并编辑知识原件" className="space-y-2 rounded-[8px] border border-line-strong bg-base p-2.5">
              <div className="flex items-center justify-between">
                <span className="font-medium text-fg">编辑原件（保存后可更新 bindings 并重新接受）</span>
                <Button variant="ghost" size="icon" aria-label="关闭编辑" onClick={() => setEditing(null)}>
                  <X className="size-3.5" aria-hidden="true" />
                </Button>
              </div>
              <textarea
                rows={6}
                value={editorText}
                onChange={(e) => setEditorText(e.target.value)}
                aria-label="知识 Markdown 原文"
                className="w-full rounded border border-line bg-side p-2 font-mono text-[10.5px] text-fg"
              />
              <div className="flex justify-end gap-1.5">
                <Button variant="ghost" size="small" onClick={() => setEditing(null)}>取消</Button>
                <Button variant="primary" size="small" disabled={busy} onClick={() => void saveEditor()}>保存原件</Button>
              </div>
            </div>
          )}

          {preview !== null && (
            <div role="dialog" aria-label="全局提升脱敏预览" className="space-y-2 rounded-[8px] border border-accent-border bg-base p-2.5">
              <div className="flex items-center justify-between">
                <span className="font-medium text-fg">脱敏预览（已剥离原项目路径与绑定）</span>
                <Button variant="ghost" size="icon" aria-label="关闭预览" onClick={() => setPreview(null)}>
                  <X className="size-3.5" aria-hidden="true" />
                </Button>
              </div>
              <pre className="max-h-36 overflow-auto rounded bg-side p-2 font-mono text-[10.5px] text-fg-subtle">{preview.sanitized_markdown}</pre>
              <div className="flex justify-end gap-1.5">
                <Button variant="ghost" size="small" onClick={() => setPreview(null)}>取消</Button>
                <Button variant="primary" size="small" disabled={busy} onClick={() => void confirmPromote()}>确认提升至全局</Button>
              </div>
            </div>
          )}
        </div>
      )}
    </div>
  );
}
