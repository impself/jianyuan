import { useState } from "react";
import type { KeyboardEvent } from "react";
import { Check, Loader2, MessageSquarePlus, Pencil, Trash2, X } from "lucide-react";
import { toast } from "sonner";

import type { SessionSummary } from "../../bindings/yuanjian/internal/app";
import type { Mode } from "../stores/useWorkspaceStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Button, fieldLook, join } from "./ui";

const sessionDisplayTitle = (session: SessionSummary): string => session.title || "新对话";

/** SessionBar：当前项目当前模式的多会话切换栏（新建、切换、重命名、删除/归档）。 */
export function SessionBar({ mode }: { mode: Mode }) {
  const project = useWorkspaceStore((store) => store.project);
  const busy = useWorkspaceStore((store) => store.busy);
  const sessions = useWorkspaceStore((store) => store.modes[mode].sessions);
  const activeID = useWorkspaceStore((store) => store.modes[mode].sessionID);
  const newSession = useWorkspaceStore((store) => store.newSession);
  const selectSession = useWorkspaceStore((store) => store.selectSession);
  const renameSession = useWorkspaceStore((store) => store.renameSession);
  const deleteSession = useWorkspaceStore((store) => store.deleteSession);

  const [editingID, setEditingID] = useState<string | null>(null);
  const [editText, setEditText] = useState("");
  const [deletingID, setDeletingID] = useState<string | null>(null);

  if (project === null) {
    return null;
  }

  const startRename = (session: SessionSummary): void => {
    setDeletingID(null);
    setEditingID(session.session_id);
    setEditText(session.custom_title ? session.title : "");
  };

  const commitRename = async (): Promise<void> => {
    const id = editingID;
    if (id === null) return;
    setEditingID(null);
    await renameSession(mode, id, editText);
  };

  const onRenameKey = (event: KeyboardEvent<HTMLInputElement>): void => {
    if (event.nativeEvent.isComposing) return;
    if (event.key === "Enter") {
      event.preventDefault();
      void commitRename();
    } else if (event.key === "Escape") {
      event.preventDefault();
      setEditingID(null);
    }
  };

  const confirmDelete = async (session: SessionSummary): Promise<void> => {
    try {
      const archived = await deleteSession(mode, session.session_id);
      setDeletingID(null);
      toast.success(archived ? "已归档会话（保留历史账本）" : "已删除空会话");
    } catch {
      setDeletingID(null);
    }
  };

  return (
    <div
      role="region"
      aria-label={mode === "coding" ? "编码会话切换栏" : "审计会话切换栏"}
      className="flex h-9 shrink-0 items-center gap-1.5 border-b border-line bg-base/50 px-4 text-xs"
    >
      <div className="flex min-w-0 flex-1 items-center gap-1 overflow-x-auto">
        {sessions.length === 0 ? (
          <span className="truncate text-[11px] text-fg-ghost">首次提问或点击「新对话」创建独立会话</span>
        ) : (
          sessions.map((session) => {
            const isActive = session.session_id === activeID;
            const title = sessionDisplayTitle(session);
            if (editingID === session.session_id) {
              return (
                <div key={session.session_id} className="flex shrink-0 items-center gap-1">
                  <input
                    type="text"
                    autoFocus
                    aria-label="编辑会话标题"
                    placeholder="留空则使用首条提问"
                    value={editText}
                    onChange={(event) => setEditText(event.target.value)}
                    onKeyDown={onRenameKey}
                    className={join(fieldLook, "h-6 w-36 px-2 text-[11px]")}
                  />
                  <Button
                    variant="ghost"
                    size="icon"
                    className="size-6 rounded-[6px]"
                    aria-label="保存会话标题"
                    onClick={() => void commitRename()}
                  >
                    <Check className="size-3 text-ok" aria-hidden="true" />
                  </Button>
                  <Button
                    variant="ghost"
                    size="icon"
                    className="size-6 rounded-[6px]"
                    aria-label="取消重命名"
                    onClick={() => setEditingID(null)}
                  >
                    <X className="size-3" aria-hidden="true" />
                  </Button>
                </div>
              );
            }
            if (deletingID === session.session_id) {
              return (
                <div
                  key={session.session_id}
                  className="flex h-6 shrink-0 items-center gap-1 rounded-full border border-bad/40 bg-bad-soft px-2 text-[11px] text-bad"
                >
                  <span>{session.turn_count > 0 ? "归档？" : "删除？"}</span>
                  <button
                    type="button"
                    aria-label="确认删除会话"
                    className="rounded px-1 font-medium hover:bg-bad/15"
                    onClick={() => void confirmDelete(session)}
                  >
                    确认
                  </button>
                  <button
                    type="button"
                    aria-label="取消删除会话"
                    className="rounded px-1 text-fg-subtle hover:bg-hover"
                    onClick={() => setDeletingID(null)}
                  >
                    取消
                  </button>
                </div>
              );
            }
            return (
              <div
                key={session.session_id}
                className={join(
                  "group flex h-6 max-w-48 shrink-0 items-center gap-1 rounded-full border px-2 transition-colors",
                  isActive
                    ? "border-accent-border bg-accent-soft text-accent"
                    : "border-line bg-pill text-fg-subtle hover:border-line-strong hover:text-fg",
                )}
              >
                <button
                  type="button"
                  title={title}
                  onClick={() => void selectSession(mode, session.session_id)}
                  onDoubleClick={() => startRename(session)}
                  className="flex min-w-0 items-center gap-1.5 text-left text-[11px]"
                >
                  {session.running && (
                    <Loader2 className="size-3 shrink-0 animate-spin text-accent motion-reduce:animate-none" aria-label="运行中" />
                  )}
                  <span className="max-w-28 truncate">{title}</span>
                  <span className="num text-[10px] text-fg-ghost">{session.turn_count}</span>
                </button>
                <button
                  type="button"
                  aria-label={`重命名 ${title}`}
                  title="重命名会话"
                  onClick={() => startRename(session)}
                  className="hidden size-4 shrink-0 items-center justify-center rounded text-fg-ghost hover:bg-hover hover:text-fg group-focus-within:flex group-hover:flex"
                >
                  <Pencil className="size-2.5" aria-hidden="true" />
                </button>
                <button
                  type="button"
                  aria-label={session.turn_count > 0 ? `归档 ${title}` : `删除 ${title}`}
                  title={session.turn_count > 0 ? "归档会话（保留账本）" : "删除空会话"}
                  onClick={() => setDeletingID(session.session_id)}
                  className="hidden size-4 shrink-0 items-center justify-center rounded text-fg-ghost hover:bg-bad-soft hover:text-bad group-focus-within:flex group-hover:flex"
                >
                  <Trash2 className="size-2.5" aria-hidden="true" />
                </button>
              </div>
            );
          })
        )}
      </div>

      <Button
        variant="ghost"
        size="small"
        disabled={busy}
        className="h-6 shrink-0 gap-1 rounded-full px-2 text-[11px]"
        aria-label={mode === "coding" ? "新建编码对话" : "新建审计对话"}
        title="新建独立上下文会话"
        onClick={() => void newSession(mode)}
      >
        <MessageSquarePlus className="size-3.5" aria-hidden="true" />
        <span>新对话</span>
      </Button>
    </div>
  );
}
