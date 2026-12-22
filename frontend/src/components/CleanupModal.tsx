import { useState } from "react";
import { Sparkles, X } from "lucide-react";
import { toast } from "sonner";

import { CodingService } from "../../bindings/yuanjian/internal/app";
import type { CleanupClue, CleanupReport } from "../../bindings/yuanjian/internal/coding";
import { describeError } from "../lib/errors";
import { useLayoutStore } from "../stores/useLayoutStore";
import { useWorkspaceStore } from "../stores/useWorkspaceStore";
import { Button, Chip } from "./ui";

function clueKey(clue: CleanupClue, idx: number): string {
  return `${clue.category}:${clue.path}:${clue.symbol_ref ?? idx}`;
}

/** CleanupModal：只读代码库大扫除面板；勾选后仅创建单个隔离 Worktree 清理任务交审批，绝不自动改原目录。 */
export function CleanupModal() {
  const project = useWorkspaceStore((store) => store.project);
  const [open, setOpen] = useState(false);
  const [busy, setBusy] = useState(false);
  const [creating, setCreating] = useState(false);
  const [report, setReport] = useState<CleanupReport | null>(null);
  const [selected, setSelected] = useState<Set<string>>(new Set());
  const [error, setError] = useState<string | null>(null);

  if (project === null) {
    return null;
  }

  const runScan = async (): Promise<void> => {
    setOpen(true);
    setBusy(true);
    setError(null);
    try {
      const next = await CodingService.ScanTechnicalDebt(project.ProjectID);
      setReport(next);
      setSelected(new Set());
    } catch (err) {
      setError(describeError(err));
    } finally {
      setBusy(false);
    }
  };

  const toggle = (key: string): void => {
    setSelected((prev) => {
      const next = new Set(prev);
      if (next.has(key)) next.delete(key);
      else next.add(key);
      return next;
    });
  };

  const createCleanupTask = async (): Promise<void> => {
    if (report === null || selected.size === 0) return;
    const clues = (report.clues ?? []).filter((clue, idx) => selected.has(clueKey(clue, idx)));
    if (clues.length === 0) return;
    setCreating(true);
    setError(null);
    try {
      const taskID = await CodingService.CreateCleanupTask(project.ProjectID, clues);
      toast.success(`已创建待审批清理任务 ${taskID.slice(-6)}（未改动原目录）`);
      setOpen(false);
      useLayoutStore.setState((cur) => ({ workOpen: true, inspectorTab: "diff", diffVersion: cur.diffVersion + 1 }));
    } catch (err) {
      setError(describeError(err));
    } finally {
      setCreating(false);
    }
  };

  return (
    <div>
      <Button variant="ghost" size="small" disabled={busy} onClick={() => void runScan()}>
        <Sparkles className="size-3.5" aria-hidden="true" />
        代码大扫除
      </Button>

      {open && (
        <div
          role="dialog"
          aria-label="代码库大扫除报告"
          className="fixed inset-0 z-50 flex items-center justify-center bg-black/45 p-6"
        >
          <div className="prism-popover flex max-h-[80vh] w-full max-w-2xl flex-col gap-3 rounded-[14px] border border-line-strong p-4 text-xs">
            <div className="flex items-center justify-between gap-2">
              <div className="space-y-0.5">
                <h3 className="text-sm font-semibold text-fg">代码库大扫除（只读核验线索）</h3>
                <p className="text-[11px] text-fg-ghost">
                  绝不自动删除代码；勾选确认后仅生成单个隔离 Worktree 清理任务，需经右侧审批面板批准才落盘。
                </p>
              </div>
              <Button variant="ghost" size="icon" aria-label="关闭大扫除面板" onClick={() => setOpen(false)}>
                <X className="size-4" aria-hidden="true" />
              </Button>
            </div>

            {error !== null && <p role="alert" className="text-bad">{error}</p>}
            {busy && <p className="text-fg-subtle">正在基于 L1 调用图执行只读扫描…</p>}

            {!busy && report !== null && (() => {
              const clues = report.clues ?? [];
              const protectedFiles = report.protected ?? [];
              return (
                <div className="min-h-0 flex-1 space-y-2 overflow-y-auto">
                  <p className="text-[11px] text-fg-subtle">
                    共发现 {clues.length} 条线索 · 已受保护跳过 {protectedFiles.length} 个测试/构建脚本
                  </p>
                  {clues.length === 0 ? (
                    <p className="text-fg-ghost">未发现明显孤儿文件、不可达孤岛或重复函数簇。</p>
                  ) : (
                    <ul className="space-y-1.5">
                      {clues.map((clue, idx) => {
                        const key = clueKey(clue, idx);
                        return (
                          <li key={key} className="flex items-start gap-2 rounded-[8px] border border-line bg-pill/50 p-2.5">
                            <input
                              type="checkbox"
                              aria-label={`勾选线索 ${clue.symbol_ref || clue.path}`}
                              checked={selected.has(key)}
                              onChange={() => toggle(key)}
                              className="mt-0.5"
                            />
                            <div className="min-w-0 flex-1 space-y-1">
                              <div className="flex flex-wrap items-center gap-1.5">
                                <Chip tone={clue.confidence === "high" ? "warn" : "neutral"} className="h-4 text-[10px]">
                                  {clue.confidence === "high" ? "高置信" : "中置信"}
                                </Chip>
                                <Chip tone="accent" className="h-4 text-[10px]">{clue.category}</Chip>
                                <span className="truncate font-mono text-fg">{clue.symbol_ref || clue.path}</span>
                              </div>
                              <p className="text-[11px] text-fg-subtle">{clue.reason}（{clue.evidence}）</p>
                            </div>
                          </li>
                        );
                      })}
                    </ul>
                  )}
                </div>
              );
            })()}

            <div className="flex items-center justify-between gap-2 border-t border-line pt-2.5">
              <span className="text-[11px] text-fg-ghost">已勾选 {selected.size} 条待审批线索</span>
              <div className="flex items-center gap-2">
                <Button variant="secondary" size="small" onClick={() => setOpen(false)}>关闭</Button>
                <Button
                  variant="primary"
                  size="small"
                  disabled={creating || busy || selected.size === 0}
                  onClick={() => void createCleanupTask()}
                >
                  {creating ? "创建中…" : `创建清理任务 (${selected.size})`}
                </Button>
              </div>
            </div>
          </div>
        </div>
      )}
    </div>
  );
}
